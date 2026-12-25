package detector

import (
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"gpustack.ai/gpustack/pkg/device"
)

// ReadRDMAPortHealth reads physical RDMA port metadata and all 13 canonical link-health counters
// under sysfsRoot using read-only sysfs attributes (without querying host Generic Netlink).
func ReadRDMAPortHealth(sysfsRoot string) (device.RDMAPortHealthSnapshot, error) {
	return readRDMAPortHealth(sysfsRoot, true, nil)
}

// ReadRDMAPortInfo reads physical RDMA port metadata under sysfsRoot without reading port counters
// or opening Generic Netlink sockets.
func ReadRDMAPortInfo(sysfsRoot string) ([]device.RDMAPortInfo, error) {
	snap, err := readRDMAPortHealth(sysfsRoot, false, nil)
	if err != nil {
		return nil, err
	}
	return snap.Ports, nil
}

type rdmaDiscoveredPort struct {
	info        device.RDMAPortInfo
	portRel     string
	devResolved string
}

func readRDMAPortHealth(
	sysfsRoot string,
	includeCounters bool,
	fetchEthtool ethtoolStatsFetcher,
) (device.RDMAPortHealthSnapshot, error) {
	now := time.Now().UTC()
	s, err := newSysfsTree(sysfsRoot)
	if err != nil {
		return device.RDMAPortHealthSnapshot{}, fmt.Errorf("open sysfs: %w", err)
	}

	present, err := rdmaPathPresent(s, sysfsInfinibandDir)
	if err != nil {
		return device.RDMAPortHealthSnapshot{}, fmt.Errorf("stat %s: %w", sysfsInfinibandDir, err)
	}
	if !present {
		return device.RDMAPortHealthSnapshot{Timestamp: now}, nil
	}

	entries, err := s.readDir(sysfsInfinibandDir)
	if err != nil {
		return device.RDMAPortHealthSnapshot{}, fmt.Errorf("list %s: %w", sysfsInfinibandDir, err)
	}

	discovered := make([]rdmaDiscoveredPort, 0, len(entries))
	for _, entry := range entries {
		adapter := entry.Name()
		if isSoftwareRDMAAdapterName(adapter) {
			continue
		}

		adapterRel := filepath.Join(sysfsInfinibandDir, adapter)
		isDir, derr := s.isDir(adapterRel)
		if derr != nil || !isDir {
			continue
		}
		if isSoftwareRDMANodeDesc(s.attrOrEmpty(filepath.Join(adapterRel, "node_desc"))) {
			continue
		}

		devResolved, rerr := s.resolve(filepath.Join(adapterRel, "device"))
		if rerr != nil {
			continue
		}
		devRel, rerr := s.relTo(devResolved)
		if rerr != nil {
			continue
		}

		busName, virtual := rdmaParentBus(s, devResolved, devRel)
		if virtual {
			continue
		}
		if s.exists(filepath.Join(devRel, "physfn")) {
			continue
		}

		busType, pciBDF, allocUnit := classifyPhysicalRDMABus(busName, devRel)
		if busType != device.RDMABusPCI && busType != device.RDMABusUB {
			continue
		}
		numaNode := readSysfsNUMANode(s, filepath.Join(devRel, "numa_node"))

		portsRel := filepath.Join(adapterRel, "ports")
		portEntries, perr := s.readDir(portsRel)
		if perr != nil {
			continue
		}

		portNums := make([]uint32, 0, len(portEntries))
		for _, pe := range portEntries {
			n, nerr := strconv.ParseUint(pe.Name(), 10, 32)
			if nerr != nil || n == 0 {
				continue
			}
			pRel := filepath.Join(portsRel, pe.Name())
			pDir, pderr := s.isDir(pRel)
			if pderr != nil || !pDir {
				continue
			}
			portNums = append(portNums, uint32(n))
		}
		if len(portNums) == 0 {
			continue
		}
		sort.Slice(portNums, func(i, j int) bool { return portNums[i] < portNums[j] })
		singlePort := len(portNums) == 1

		for _, portNum := range portNums {
			portRel := filepath.Join(portsRel, strconv.FormatUint(uint64(portNum), 10))
			state, stateCode := device.ParseRDMAPortState(s.attrOrEmpty(filepath.Join(portRel, "state")))
			physState := sysfsEnumName(s.attrOrEmpty(filepath.Join(portRel, "phys_state")))
			linkLayer := s.attrOrEmpty(filepath.Join(portRel, "link_layer"))
			rateGbps := parseRDMARateGbps(s.attrOrEmpty(filepath.Join(portRel, "rate")))
			netdev := resolveRDMAPortNetdev(s, devRel, portRel, portNum, singlePort)

			discovered = append(discovered, rdmaDiscoveredPort{
				info: device.RDMAPortInfo{
					Adapter:        adapter,
					Port:           portNum,
					Bus:            busType,
					AllocationUnit: allocUnit,
					LinkLayer:      linkLayer,
					State:          state,
					StateCode:      stateCode,
					PhysState:      physState,
					RateGbps:       rateGbps,
					Netdev:         netdev,
					PCIBDF:         pciBDF,
					NUMANode:       cloneInt32Ptr(numaNode),
				},
				portRel:     portRel,
				devResolved: devResolved,
			})
		}
	}

	sort.Slice(discovered, func(i, j int) bool {
		if discovered[i].info.Adapter != discovered[j].info.Adapter {
			return discovered[i].info.Adapter < discovered[j].info.Adapter
		}
		return discovered[i].info.Port < discovered[j].info.Port
	})

	snap := device.RDMAPortHealthSnapshot{
		Timestamp: now,
		Ports:     make([]device.RDMAPortInfo, len(discovered)),
	}
	if !includeCounters {
		for i := range discovered {
			snap.Ports[i] = discovered[i].info
		}
		return snap, nil
	}

	var ethtoolStats map[string]ethtoolLinkStats
	if fetchEthtool != nil {
		targets := collectEthtoolTargets(s, discovered)
		if len(targets) > 0 {
			ethtoolStats = fetchEthtool(sysfsRoot, targets)
		}
	}

	snap.Counters = make([]device.RDMAPortCounters, len(discovered))
	for i := range discovered {
		info := discovered[i].info
		netdevOwned := isEthernetLinkLayer(info.LinkLayer) && netdevBelongsToDevice(s, info.Netdev, discovered[i].devResolved)
		var eth ethtoolLinkStats
		if netdevOwned && ethtoolStats != nil {
			eth = ethtoolStats[info.Netdev]
		}
		counters := readRDMAPortCounters(s, discovered[i].portRel, info, netdevOwned, eth)
		supported := counters.ComputeSupportedCounters()
		counters.SupportedCounters = supported
		info.SupportedCounters = slices.Clone(supported)

		snap.Ports[i] = info
		snap.Counters[i] = counters
	}
	return snap, nil
}

func isSoftwareRDMAAdapterName(adapter string) bool {
	return strings.HasPrefix(adapter, "rxe") || strings.HasPrefix(adapter, "siw")
}

func isSoftwareRDMANodeDesc(desc string) bool {
	lower := strings.ToLower(strings.TrimSpace(desc))
	if lower == "" {
		return false
	}
	return strings.HasPrefix(lower, "software iwarp") ||
		strings.HasPrefix(lower, "soft-roce") ||
		strings.HasPrefix(lower, "rxe")
}

func netdevBelongsToDevice(s *sysfsTree, netdev, devResolved string) bool {
	if !isSafeNetdevName(netdev) || devResolved == "" {
		return false
	}
	ndDev, err := s.resolve(filepath.Join(sysfsNetClassDir, netdev, "device"))
	if err != nil {
		return false
	}
	return ndDev == devResolved || strings.HasPrefix(ndDev, devResolved+string(filepath.Separator))
}

func classifyPhysicalRDMABus(busName, devRel string) (busType device.RDMABusType, pciBDF, allocationUnit string) {
	base := filepath.Base(devRel)
	switch busName {
	case "pci":
		if canon, ok := device.NormalizePCIBDF(base); ok {
			return device.RDMABusPCI, canon, canon
		}
		return device.RDMABusPCI, "", base
	case "ub":
		return device.RDMABusUB, "", base
	default:
		return device.RDMABusUnknown, "", base
	}
}

func readSysfsNUMANode(s *sysfsTree, rel string) *int32 {
	raw, err := s.attr(rel)
	if err != nil || raw == "" {
		return nil
	}
	v, err := strconv.ParseInt(raw, 10, 32)
	if err != nil || v < 0 {
		return nil
	}
	n := int32(v)
	return &n
}

func cloneInt32Ptr(p *int32) *int32 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func parseRDMARateGbps(raw string) *float64 {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	fields := strings.Fields(trimmed)
	if len(fields) == 0 {
		return nil
	}

	var numStr, unitStr string
	if len(fields) >= 2 {
		numStr = fields[0]
		unitStr = fields[1]
	} else {
		// Handle compact forms without a space, such as "100Gbps".
		idx := 0
		for idx < len(fields[0]) && ((fields[0][idx] >= '0' && fields[0][idx] <= '9') || fields[0][idx] == '.') {
			idx++
		}
		numStr = fields[0][:idx]
		unitStr = fields[0][idx:]
	}

	val, err := strconv.ParseFloat(numStr, 64)
	if err != nil || math.IsNaN(val) || math.IsInf(val, 0) || val <= 0 {
		return nil
	}

	var multiplier float64
	switch strings.ToLower(strings.TrimRight(unitStr, ",;")) {
	case "gb/sec", "gb/s", "gbps":
		multiplier = 1
	case "mb/sec", "mb/s", "mbps":
		multiplier = 1e-3
	case "tb/sec", "tb/s", "tbps":
		multiplier = 1e3
	default:
		return nil
	}
	gbps := val * multiplier
	if math.IsNaN(gbps) || math.IsInf(gbps, 0) || gbps <= 0 {
		return nil
	}
	return &gbps
}

func resolveRDMAPortNetdev(s *sysfsTree, devRel, portRel string, portNum uint32, singlePort bool) string {
	// 1. Prefer a matching physical PF under device/net so VLAN or bond subinterfaces in GID
	// slot 0 never shadow PF counters.
	if netdev := resolveNetdevFromDeviceNet(s, devRel, portNum, singlePort); netdev != "" {
		return netdev
	}
	// 2. Fall back to ports/<P>/gid_attrs/ndevs/* sorted numerically by GID index when
	// device/net is absent or yields no match (for example after ub-host-device-cni moves ens*
	// into a Pod netns).
	return resolveNetdevFromGIDAttrs(s, portRel)
}

func resolveNetdevFromDeviceNet(s *sysfsTree, devRel string, portNum uint32, singlePort bool) string {
	netDirRel := filepath.Join(devRel, "net")
	entries, err := s.readDir(netDirRel)
	if err != nil || len(entries) == 0 {
		return ""
	}

	netdevs := make([]string, 0, len(entries))
	physPortNames := make(map[string]string, len(entries))
	for _, entry := range entries {
		name := entry.Name()
		if !isSafeNetdevName(name) {
			continue
		}
		isDir, derr := s.isDir(filepath.Join(netDirRel, name))
		if derr != nil || !isDir {
			continue
		}
		physName := s.attrOrEmpty(filepath.Join(netDirRel, name, "phys_port_name"))
		if isSwitchdevRepresentorPortName(physName) {
			continue
		}
		netdevs = append(netdevs, name)
		physPortNames[name] = physName
	}
	if len(netdevs) == 0 {
		return ""
	}
	sort.Strings(netdevs)

	// (1a) Match dev_port == port-1, accepting only a unique match so multi-port devices whose
	// interfaces all report dev_port == 0 fall through to phys_port_name.
	wantDevPort := uint64(portNum - 1)
	matchedDevPort := ""
	matchCount := 0
	for _, nd := range netdevs {
		raw, rerr := s.attr(filepath.Join(netDirRel, nd, "dev_port"))
		if rerr != nil {
			continue
		}
		dp, perr := strconv.ParseUint(raw, 10, 32)
		if perr == nil && dp == wantDevPort {
			matchedDevPort = nd
			matchCount++
		}
	}
	if matchCount == 1 {
		return matchedDevPort
	}

	// (1b) Single netdev on a single-port adapter.
	if singlePort && len(netdevs) == 1 {
		return netdevs[0]
	}

	// (1c) Match phys_port_name (p<port-1> or p<port>, plus c<C>p<N>). When any netdev on the
	// adapter uses 0-based naming (p0 / c<C>p0), prefer port-1 first; otherwise prefer port first
	// so 1-based multi-port adapters (p1/p2) do not map port 2 onto p1.
	hasZeroBased := false
	for _, nd := range netdevs {
		if physPortNameMatches(physPortNames[nd], 0) {
			hasZeroBased = true
			break
		}
	}
	candidates := [2]uint32{portNum, portNum - 1}
	if hasZeroBased {
		candidates = [2]uint32{portNum - 1, portNum}
	}
	for _, wantIdx := range candidates {
		for _, nd := range netdevs {
			if physPortNameMatches(physPortNames[nd], wantIdx) {
				return nd
			}
		}
	}

	return ""
}

func isSwitchdevRepresentorPortName(physPortName string) bool {
	if physPortName == "" {
		return false
	}
	lower := strings.ToLower(strings.TrimSpace(physPortName))
	return strings.Contains(lower, "vf") || strings.Contains(lower, "sf") || strings.Contains(lower, "pf")
}

func physPortNameMatches(physPortName string, portIdx uint32) bool {
	if physPortName == "" {
		return false
	}
	want := fmt.Sprintf("p%d", portIdx)
	if physPortName == want {
		return true
	}
	if strings.HasPrefix(physPortName, "c") && strings.HasSuffix(physPortName, want) {
		mid := physPortName[1 : len(physPortName)-len(want)]
		if len(mid) == 0 {
			return false
		}
		for i := 0; i < len(mid); i++ {
			if mid[i] < '0' || mid[i] > '9' {
				return false
			}
		}
		return true
	}
	return false
}

func resolveNetdevFromGIDAttrs(s *sysfsTree, portRel string) string {
	ndevsRel := filepath.Join(portRel, "gid_attrs", "ndevs")
	entries, err := s.readDir(ndevsRel)
	if err != nil || len(entries) == 0 {
		return ""
	}

	indices := make([]int, 0, len(entries))
	for _, entry := range entries {
		idx, perr := strconv.Atoi(entry.Name())
		if perr != nil || idx < 0 {
			continue
		}
		indices = append(indices, idx)
	}
	sort.Ints(indices)

	limit := len(indices)
	if limit > rdmaPortAttrMaxEntries {
		limit = rdmaPortAttrMaxEntries
	}
	for i := 0; i < limit; i++ {
		val, rerr := s.attr(filepath.Join(ndevsRel, strconv.Itoa(indices[i])))
		if rerr != nil || val == "" {
			continue
		}
		if !isSafeNetdevName(val) {
			continue
		}
		return val
	}
	return ""
}

func isSafeNetdevName(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	return !strings.ContainsAny(name, "/\\")
}

func isEthernetLinkLayer(linkLayer string) bool {
	return strings.EqualFold(strings.TrimSpace(linkLayer), "Ethernet")
}

func collectEthtoolTargets(s *sysfsTree, discovered []rdmaDiscoveredPort) []ethtoolQueryTarget {
	seen := make(map[string]struct{}, len(discovered))
	var targets []ethtoolQueryTarget
	for i := range discovered {
		info := discovered[i].info
		if !isEthernetLinkLayer(info.LinkLayer) || !netdevBelongsToDevice(s, info.Netdev, discovered[i].devResolved) {
			continue
		}
		if _, dup := seen[info.Netdev]; dup {
			continue
		}
		seen[info.Netdev] = struct{}{}

		ifindex := 0
		if raw, err := s.attr(filepath.Join(sysfsNetClassDir, info.Netdev, "ifindex")); err == nil {
			if n, perr := strconv.Atoi(raw); perr == nil && n > 0 {
				ifindex = n
			}
		}
		targets = append(targets, ethtoolQueryTarget{
			netdev:  info.Netdev,
			ifindex: ifindex,
		})
	}
	return targets
}

func readRDMAPortCounters(
	s *sysfsTree,
	portRel string,
	info device.RDMAPortInfo,
	netdevOwned bool,
	eth ethtoolLinkStats,
) device.RDMAPortCounters {
	c := device.RDMAPortCounters{
		Adapter:   info.Adapter,
		Port:      info.Port,
		LinkLayer: info.LinkLayer,
		State:     info.State,
		StateCode: info.StateCode,
	}

	isEth := netdevOwned
	netRel := ""
	if isEth {
		netRel = filepath.Join(sysfsNetClassDir, info.Netdev)
	}

	// 1. link_down: hw_counters/link_downed -> Ethernet carrier_down_count -> counters/link_downed.
	c.LinkDown = readSysfsUint64(s, filepath.Join(portRel, "hw_counters", "link_downed"))
	if c.LinkDown == nil && isEth {
		c.LinkDown = readSysfsUint64(s, filepath.Join(netRel, "carrier_down_count"))
	}
	if c.LinkDown == nil {
		c.LinkDown = readSysfsUint64(s, filepath.Join(portRel, "counters", "link_downed"))
	}

	// 2. pcs_symbol_errors: ethtool ETH_PHY -> hw_counters aliases -> counters/symbol_error.
	c.PCSSymbolErrors = cloneUint64Ptr(eth.PCSSymbolErrors)
	if c.PCSSymbolErrors == nil {
		c.PCSSymbolErrors = readFirstSysfsUint64(
			s,
			filepath.Join(portRel, "hw_counters", "phy_symbol_errors"),
			filepath.Join(portRel, "hw_counters", "symbol_error_counter"),
			filepath.Join(portRel, "hw_counters", "pcs_symbol_err"),
			filepath.Join(portRel, "hw_counters", "symbol_error"),
			filepath.Join(portRel, "counters", "symbol_error"),
		)
	}

	// 3. fec_corrected_bits: ethtool CORR_BITS -> hw_counters aliases.
	c.FECCorrectedBits = cloneUint64Ptr(eth.FECCorrectedBits)
	if c.FECCorrectedBits == nil {
		c.FECCorrectedBits = readFirstSysfsUint64(
			s,
			filepath.Join(portRel, "hw_counters", "rx_corrected_bits"),
			filepath.Join(portRel, "hw_counters", "fec_corrected_bits"),
		)
	}

	// 4. fec_corrected_blocks: ethtool CORRECTED -> hw_counters/fec_corrected_blocks.
	c.FECCorrectedBlocks = cloneUint64Ptr(eth.FECCorrectedBlocks)
	if c.FECCorrectedBlocks == nil {
		c.FECCorrectedBlocks = readSysfsUint64(s, filepath.Join(portRel, "hw_counters", "fec_corrected_blocks"))
	}

	// 5. fec_uncorrectable_blocks: ethtool UNCORR -> hw_counters/fec_uncorrectable_blocks.
	c.FECUncorrectableBlocks = cloneUint64Ptr(eth.FECUncorrectableBlocks)
	if c.FECUncorrectableBlocks == nil {
		c.FECUncorrectableBlocks = readSysfsUint64(s, filepath.Join(portRel, "hw_counters", "fec_uncorrectable_blocks"))
	}

	// 6. port_rcv_errors: hw_counters -> counters.
	c.PortRcvErrors = readFirstSysfsUint64(
		s,
		filepath.Join(portRel, "hw_counters", "port_rcv_errors"),
		filepath.Join(portRel, "counters", "port_rcv_errors"),
	)

	// 7. port_xmit_discards: hw_counters -> counters.
	c.PortXmitDiscards = readFirstSysfsUint64(
		s,
		filepath.Join(portRel, "hw_counters", "port_xmit_discards"),
		filepath.Join(portRel, "counters", "port_xmit_discards"),
	)

	// 8. excessive_buffer_overrun_errors: hw_counters -> counters.
	c.ExcessiveBufferOverrunErrors = readFirstSysfsUint64(
		s,
		filepath.Join(portRel, "hw_counters", "excessive_buffer_overrun_errors"),
		filepath.Join(portRel, "counters", "excessive_buffer_overrun_errors"),
	)

	// 9. np_cnp_sent: hw_counters only.
	c.NPCNPSent = readSysfsUint64(s, filepath.Join(portRel, "hw_counters", "np_cnp_sent"))

	// 10. rp_cnp_handled: hw_counters only.
	c.RPCNPHandled = readSysfsUint64(s, filepath.Join(portRel, "hw_counters", "rp_cnp_handled"))

	// 11. out_of_buffer: hw_counters only.
	c.OutOfBuffer = readSysfsUint64(s, filepath.Join(portRel, "hw_counters", "out_of_buffer"))

	// 12. rx_bytes: 4-byte word counters (x4) -> Ethernet statistics/rx_bytes (x1).
	c.RxBytes = readFirstSysfsUint64Scaled(
		s,
		4,
		filepath.Join(portRel, "hw_counters", "port_rcv_data"),
		filepath.Join(portRel, "counters_ext", "port_rcv_data_64"),
		filepath.Join(portRel, "counters", "port_rcv_data"),
	)
	if c.RxBytes == nil && isEth {
		c.RxBytes = readSysfsUint64(s, filepath.Join(netRel, "statistics", "rx_bytes"))
	}

	// 13. tx_bytes: 4-byte word counters (x4) -> Ethernet statistics/tx_bytes (x1).
	c.TxBytes = readFirstSysfsUint64Scaled(
		s,
		4,
		filepath.Join(portRel, "hw_counters", "port_xmit_data"),
		filepath.Join(portRel, "counters_ext", "port_xmit_data_64"),
		filepath.Join(portRel, "counters", "port_xmit_data"),
	)
	if c.TxBytes == nil && isEth {
		c.TxBytes = readSysfsUint64(s, filepath.Join(netRel, "statistics", "tx_bytes"))
	}

	return c
}

func readSysfsUint64(s *sysfsTree, rel string) *uint64 {
	raw, err := s.attr(rel)
	if err != nil || raw == "" || strings.HasPrefix(raw, "-") {
		return nil
	}
	v, err := strconv.ParseUint(raw, 10, 64)
	if err != nil || v == math.MaxUint64 {
		return nil
	}
	return &v
}

func readFirstSysfsUint64(s *sysfsTree, rels ...string) *uint64 {
	for _, rel := range rels {
		if v := readSysfsUint64(s, rel); v != nil {
			return v
		}
	}
	return nil
}

func readFirstSysfsUint64Scaled(s *sysfsTree, scale uint64, rels ...string) *uint64 {
	for _, rel := range rels {
		ptr := readSysfsUint64(s, rel)
		if ptr == nil {
			continue
		}
		if scale > 1 && *ptr > math.MaxUint64/scale {
			continue
		}
		scaled := *ptr * scale
		if scaled == math.MaxUint64 {
			continue
		}
		return &scaled
	}
	return nil
}

func cloneUint64Ptr(p *uint64) *uint64 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
