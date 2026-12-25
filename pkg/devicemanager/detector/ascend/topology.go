package ascend

import (
	"strings"

	"gpustack.ai/gpustack/binding"
	"gpustack.ai/gpustack/binding/dcmi"
	"gpustack.ai/gpustack/pkg/device"
	productascend "gpustack.ai/gpustack/pkg/devicemanager/product/ascend"
	"gpustack.ai/gpustack/pkg/utils/loggerx"
)

var (
	_ device.AcceleratorTopologyDetector     = (*ascend)(nil)
	_ device.AcceleratorRDMAAffinityDetector = (*ascend)(nil)
)

type ascendTopologyNode struct {
	entry  device.DeviceTopologyEntry
	devID  int32
	fabric *device.Fabric
	handle dcmi.Device
}

// DetectAcceleratorTopology implements device.AcceleratorTopologyDetector for Ascend NPUs.
// On DCMI V1 it queries pairwise NPU topology via GetTopoInfo with sysfs PCIe fallback; on DCMI V2
// (Ascend A5) it derives pairwise UB links from shared UB fabric domains with sysfs PCIe fallback.
func (in *ascend) DetectAcceleratorTopology(noPciCheck bool) (_ device.DeviceTopologyMatrix, err error) {
	defer loggerx.RecoverWithStackScanner(func(s loggerx.Scanner, e error) {
		in.logger.Error(e, "failed to detect ascend accelerator topology")
		for s.Scan() {
			in.logger.Error(nil, s.Text())
		}
		err = e
	})

	empty := device.DeviceTopologyMatrix{Manufacturer: Manufacturer}

	pciDevs := binding.GetPCIDevices([]string{_PciVendor}, nil)
	if !noPciCheck && len(pciDevs) == 0 {
		return empty, nil
	}

	if ret := in.ensureInit(); !ret.IsSuccess() {
		if err := classifyInitOrCountError("initialize DCMI library", ret, noPciCheck, len(pciDevs)); err != nil {
			return device.DeviceTopologyMatrix{}, err
		}
		return empty, nil
	}

	apiVersion := in.dcmi.APIVersion()
	nodes, ret := in.collectTopologyNodes(apiVersion, true)
	if !ret.IsSuccess() {
		if err := classifyInitOrCountError("get ascend card list", ret, noPciCheck, len(pciDevs)); err != nil {
			return device.DeviceTopologyMatrix{}, err
		}
		return empty, nil
	}
	if len(nodes) == 0 {
		return empty, nil
	}

	queryPair := func(i, j int) (int32, dcmi.Return) {
		return nodes[i].handle.GetTopoInfo(nodes[j].handle)
	}

	return buildAscendTopologyMatrix(apiVersion, nodes, queryPair, device.GetPCIDeviceDistance), nil
}

// DetectAcceleratorRDMAAffinities implements device.AcceleratorRDMAAffinityDetector for Ascend A5.
// In DCMI V2 mode it queries GetTopoInfoByNicName for UB-bus RDMA ports (such as hrn5_*) and
// returns sparse overrides keyed by (DevicePosition, DeviceIndex, Adapter, Port). On DCMI V1 or
// when no UB RDMA ports are present it returns nil so callers retain sysfs PCIe distances.
func (in *ascend) DetectAcceleratorRDMAAffinities(
	_ bool,
	devices []device.NormalizedTopologyDevice,
	ports []device.RDMAPortInfo,
) (_ []device.AcceleratorRDMAAffinity, err error) {
	defer loggerx.RecoverWithStackScanner(func(s loggerx.Scanner, e error) {
		in.logger.Error(e, "failed to detect ascend RDMA affinities")
		for s.Scan() {
			in.logger.Error(nil, s.Text())
		}
		err = e
	})

	if len(devices) == 0 || !hasUBRDMAPort(ports) {
		return nil, nil
	}

	if ret := in.ensureInit(); !ret.IsSuccess() {
		if ret.IsAPIUnavailable() {
			return nil, nil
		}
		return nil, ret
	}

	apiVersion := in.dcmi.APIVersion()
	if apiVersion != dcmi.APIVersionV2 {
		return nil, nil
	}

	nodes, ret := in.collectTopologyNodes(apiVersion, false)
	if !ret.IsSuccess() {
		if ret.IsAPIUnavailable() {
			return nil, nil
		}
		return nil, ret
	}

	queryNic := func(nodeIdx int, adapter string) (int32, dcmi.Return) {
		return nodes[nodeIdx].handle.GetTopoInfoByNicName(adapter)
	}

	return resolveAscendRDMAAffinities(apiVersion, devices, ports, nodes, queryNic), nil
}

func (in *ascend) collectTopologyNodes(apiVersion dcmi.APIVersion, includeDetails bool) ([]ascendTopologyNode, dcmi.Return) {
	_, cardList, ret := in.dcmi.GetCardList()
	if !ret.IsSuccess() {
		return nil, ret
	}
	if len(cardList) == 0 {
		return nil, dcmi.SUCCESS
	}

	nodes := make([]ascendTopologyNode, 0, len(cardList))
	for _, card := range cardList {
		logger := in.logger.WithValues("card", card)

		cnt, cntRet := in.dcmi.GetDeviceNumInCard(card)
		if !cntRet.IsSuccess() {
			logger.V(3).Error(cntRet, "failed to get device count in card for topology")
			continue
		}

		for i := int32(0); i < cnt; i++ {
			devLogger := logger.WithValues("index", i)
			dev := in.dcmi.GetDeviceHandleByCardAndIndex(card, i)

			if typ, typRet := dev.GetType(); typRet.IsSuccess() && typ != dcmi.NPU_TYPE {
				continue
			}

			uuid, _ := deviceUUID(dev)
			pciBusID, _ := devicePCIBusID(dev)
			if canon, ok := device.NormalizePCIBDF(pciBusID); ok {
				pciBusID = canon
			} else {
				pciBusID = ""
			}

			phyID, phyRet := dev.GetPhysicalID()
			if !phyRet.IsSuccess() && card >= 0 {
				phyID = uint32(card)
			}

			entry := device.DeviceTopologyEntry{
				Index: phyID,
				BDF:   pciBusID,
				UUID:  uuid,
			}

			var fabric *device.Fabric
			if includeDetails {
				infoHandler := dev.GetChipInfoV()
				chipInfo, chipRet := infoHandler.V2()
				if !chipRet.IsSuccess() {
					chipInfo, chipRet = infoHandler.V1()
				}
				if chipRet.IsSuccess() {
					entry.Name = chipInfo.GetChipName()
				}

				topo := device.ConstructTopology(pciBusID, "", "", nil)
				applyFallbackAffinity(&topo, dev.GetAffinityCPUInfo, binding.MapCPUAffinityStrToNumaNode)
				entry.CPUAffinity = topo.CpuAffinity
				entry.NUMAAffinity = topo.NumaAffinity

				if apiVersion == dcmi.APIVersionV2 {
					fabric = in.readFabric(dev, card, i, devLogger)
				}
			}

			nodes = append(nodes, ascendTopologyNode{
				entry:  entry,
				devID:  card,
				fabric: fabric,
				handle: dev,
			})
		}
	}

	return nodes, dcmi.SUCCESS
}

func buildAscendTopologyMatrix(
	apiVersion dcmi.APIVersion,
	nodes []ascendTopologyNode,
	queryPair func(i, j int) (int32, dcmi.Return),
	pciDistance func(bdfA, bdfB string) device.TopologyDistance,
) device.DeviceTopologyMatrix {
	n := len(nodes)
	matrix := device.DeviceTopologyMatrix{
		Manufacturer: Manufacturer,
		Devices:      make([]device.DeviceTopologyEntry, n),
		Distances:    make([][]device.TopologyDistance, n),
	}
	if n == 0 {
		return matrix
	}

	pairLabels := make(map[[2]int]string)
	for i := range nodes {
		matrix.Devices[i] = nodes[i].entry
		matrix.Distances[i] = make([]device.TopologyDistance, n)
		matrix.Distances[i][i] = device.TopologyDistanceSelf
	}

	for i := range nodes {
		nodeI := nodes[i]
		for j := i + 1; j < len(nodes); j++ {
			nodeJ := nodes[j]
			var (
				dist      = device.TopologyDistanceUnknown
				fastLabel string
			)

			if apiVersion == dcmi.APIVersionV2 {
				if shareValidUBFabric(nodeI.fabric, nodeJ.fabric, func() device.TopologyDistance {
					if pciDistance == nil {
						return device.TopologyDistanceUnknown
					}
					return pciDistance(nodeI.entry.BDF, nodeJ.entry.BDF)
				}) {
					dist = device.TopologyDistanceLink
					fastLabel = "UB"
				} else if pciDistance != nil {
					dist = pciDistance(nodeI.entry.BDF, nodeJ.entry.BDF)
				}
			} else {
				if queryPair != nil {
					if topoType, ret := queryPair(i, j); ret.IsSuccess() {
						dist, fastLabel = mapDCMIV1TopoType(topoType)
					}
				}
				if dist == device.TopologyDistanceUnknown && pciDistance != nil {
					dist = pciDistance(nodeI.entry.BDF, nodeJ.entry.BDF)
				}
			}

			matrix.Distances[i][j] = dist
			matrix.Distances[j][i] = dist
			if dist == device.TopologyDistanceLink && fastLabel != "" {
				pairLabels[[2]int{i, j}] = fastLabel
			}
		}
	}

	if len(pairLabels) > 0 {
		matrix.PairFastLinkLabels = pairLabels
	}

	return matrix
}

func resolveAscendRDMAAffinities(
	apiVersion dcmi.APIVersion,
	devices []device.NormalizedTopologyDevice,
	ports []device.RDMAPortInfo,
	nodes []ascendTopologyNode,
	queryNic func(nodeIdx int, adapter string) (int32, dcmi.Return),
) []device.AcceleratorRDMAAffinity {
	if apiVersion != dcmi.APIVersionV2 || len(devices) == 0 || !hasUBRDMAPort(ports) {
		return nil
	}

	const ambiguousNodeIdx = -1

	recordUnique := func(m map[string]int, key string, idx int) {
		if _, exists := m[key]; exists {
			m[key] = ambiguousNodeIdx
			return
		}
		m[key] = idx
	}
	recordUniqueU32 := func(m map[uint32]int, key uint32, idx int) {
		if _, exists := m[key]; exists {
			m[key] = ambiguousNodeIdx
			return
		}
		m[key] = idx
	}

	byUUID := make(map[string]int, len(nodes))
	byBDF := make(map[string]int, len(nodes))
	byPhyID := make(map[uint32]int, len(nodes))
	byDevID := make(map[uint32]int, len(nodes))
	for idx, node := range nodes {
		if uuid := strings.TrimSpace(node.entry.UUID); uuid != "" {
			recordUnique(byUUID, uuid, idx)
		}
		if bdf, ok := device.NormalizePCIBDF(node.entry.BDF); ok {
			recordUnique(byBDF, bdf, idx)
		}
		recordUniqueU32(byPhyID, node.entry.Index, idx)
		if node.devID >= 0 {
			recordUniqueU32(byDevID, uint32(node.devID), idx)
		}
	}

	matchNode := func(dev device.NormalizedTopologyDevice) int {
		if uuid := strings.TrimSpace(dev.UUID); uuid != "" {
			if idx, ok := byUUID[uuid]; ok && idx >= 0 {
				return idx
			}
		}
		if bdf, ok := device.NormalizePCIBDF(dev.BDF); ok {
			if idx, found := byBDF[bdf]; found && idx >= 0 {
				return idx
			}
		}
		if idx, ok := byPhyID[dev.Index]; ok && idx >= 0 {
			return idx
		}
		if idx, ok := byDevID[dev.Index]; ok && idx >= 0 {
			return idx
		}
		return -1
	}

	type queryCacheKey struct {
		nodeIdx int
		adapter string
	}
	type queryCacheVal struct {
		dist  device.TopologyDistance
		tier  device.TopologyTier
		label string
	}
	cache := make(map[queryCacheKey]queryCacheVal)

	var affinities []device.AcceleratorRDMAAffinity
	for pos, dev := range devices {
		nodeIdx := matchNode(dev)
		for _, port := range ports {
			if port.Bus != device.RDMABusUB {
				continue
			}
			adapter := strings.TrimSpace(port.Adapter)
			if adapter == "" {
				continue
			}

			val := queryCacheVal{
				dist:  device.TopologyDistanceUnknown,
				tier:  device.TopologyTierUnknown,
				label: device.TopologyDistanceUnknown.String(),
			}
			if nodeIdx >= 0 && queryNic != nil {
				key := queryCacheKey{nodeIdx: nodeIdx, adapter: adapter}
				if cached, ok := cache[key]; ok {
					val = cached
				} else {
					if topoType, ret := queryNic(nodeIdx, adapter); ret.IsSuccess() {
						dist, tier, label := mapDCMIV2NicTopoType(topoType)
						val = queryCacheVal{dist: dist, tier: tier, label: label}
					}
					cache[key] = val
				}
			}

			affinities = append(affinities, device.AcceleratorRDMAAffinity{
				DevicePosition: pos,
				DeviceIndex:    dev.Index,
				Adapter:        adapter,
				Port:           port.Port,
				Distance:       val.dist,
				Tier:           val.tier,
				Label:          val.label,
			})
		}
	}

	return affinities
}

func hasUBRDMAPort(ports []device.RDMAPortInfo) bool {
	for _, port := range ports {
		if port.Bus == device.RDMABusUB && strings.TrimSpace(port.Adapter) != "" {
			return true
		}
	}
	return false
}

// mapDCMIV1TopoType translates DCMI V1 TOPO_TYPE_* values to normalized TopologyDistance and an
// optional fast-link label. Value 8 is V1 TOPO_TYPE_BUTT and maps to TopologyDistanceUnknown.
func mapDCMIV1TopoType(topoType int32) (device.TopologyDistance, string) {
	switch topoType {
	case dcmi.TOPO_TYPE_SELF:
		return device.TopologyDistanceSelf, ""
	case dcmi.TOPO_TYPE_SYS:
		return device.TopologyDistanceSys, ""
	case dcmi.TOPO_TYPE_PHB:
		return device.TopologyDistancePHB, ""
	case dcmi.TOPO_TYPE_HCCS:
		return device.TopologyDistanceLink, "HCCS"
	case dcmi.TOPO_TYPE_PXB:
		return device.TopologyDistancePXB, ""
	case dcmi.TOPO_TYPE_PIX:
		return device.TopologyDistancePIX, ""
	case dcmi.TOPO_TYPE_SIO:
		return device.TopologyDistanceLink, "SIO"
	case dcmi.TOPO_TYPE_HCCS_SW:
		return device.TopologyDistanceLink, "HCCS"
	default:
		return device.TopologyDistanceUnknown, ""
	}
}

// mapDCMIV2NicTopoType translates DCMI V2 dcmiv2_get_topo_info_by_device_id_and_nic_name topology
// codes into distance, tier, and display label. Value 8 is V2 TOPO_TYPE_UB; values 9 and 10 are
// V2 sentinel/max codes and map to Unknown.
func mapDCMIV2NicTopoType(topoType int32) (device.TopologyDistance, device.TopologyTier, string) {
	switch topoType {
	case dcmi.TOPO_TYPE_UB:
		return device.TopologyDistanceLink, device.TopologyTierFast, "UB"
	case dcmi.TOPO_TYPE_BUTT_V2, dcmi.TOPO_TYPE_MAX:
		return device.TopologyDistanceUnknown, device.TopologyTierUnknown, device.TopologyDistanceUnknown.String()
	default:
		dist, fastLabel := mapDCMIV1TopoType(topoType)
		if dist == device.TopologyDistanceLink {
			return dist, device.TopologyTierFast, fastLabel
		}
		return dist, device.DistanceToTopologyTier(dist), dist.String()
	}
}

// shareValidUBFabric reports whether two Ascend A5 NPUs share a valid UB scale-up interconnect
// domain on the current node. When super-pod IDs are absent, it fails closed unless both NPUs
// report valid endpoints and a matching recognized standalone UB product shape.
func shareValidUBFabric(a, b *device.Fabric, pciDistFn func() device.TopologyDistance) bool {
	if a == nil || b == nil {
		return false
	}
	if !strings.EqualFold(a.Kind, fabricKindUB) || !strings.EqualFold(b.Kind, fabricKindUB) {
		return false
	}
	if a.ID != "" || b.ID != "" {
		if a.ID == "" || b.ID == "" || a.ID != b.ID {
			return false
		}
		if a.NodeIndex != "" && b.NodeIndex != "" && a.NodeIndex != b.NodeIndex {
			return false
		}
		return true
	}
	if len(a.Endpoints) == 0 || len(b.Endpoints) == 0 {
		return false
	}
	if a.Type == "" || a.Type != b.Type {
		return false
	}
	switch productascend.Type(a.Type) {
	case productascend.TypeServer8P,
		productascend.TypeServer16P,
		productascend.TypeServer32P,
		productascend.TypePod1D,
		productascend.TypePod2D:
		return true
	case productascend.TypeCard4P:
		if pciDistFn == nil {
			return false
		}
		d := pciDistFn()
		return d == device.TopologyDistanceSelf || d == device.TopologyDistancePIX
	default:
		return false
	}
}
