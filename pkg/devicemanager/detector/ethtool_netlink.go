package detector

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
)

const (
	// Standard Linux Netlink message header constants (linux/netlink.h).
	nlmsgHdrLen = 16
	nlmsgNoop   = 0x1
	nlmsgError  = 0x2
	nlmsgDone   = 0x3

	nlmFRequest = 0x1
	nlmFMulti   = 0x2

	// Standard Netlink attribute header and flag masks (linux/netlink.h).
	nlaHdrLen               = 4
	nlaFNested       uint16 = 1 << 15
	nlaFNetByteorder uint16 = 1 << 14
	nlaTypeMask      uint16 = ^(nlaFNested | nlaFNetByteorder)

	// Generic Netlink controller constants (linux/genetlink.h).
	genlHdrLen         = 4
	genlIDCtrl         = 0x10
	ctrlCmdGetFamily   = 3
	ctrlAttrFamilyID   = 1
	ctrlAttrFamilyName = 2

	// Ethtool Generic Netlink family and command constants (linux/ethtool_netlink.h).
	ethtoolGenlName    = "ethtool"
	ethtoolGenlVersion = 1

	ethtoolMsgFECGet   = 29
	ethtoolMsgStatsGet = 32

	// Common ethtool request header attributes (ETHTOOL_A_HEADER_*).
	ethtoolAHeaderDevIndex = 1
	ethtoolAHeaderDevName  = 2
	ethtoolAHeaderFlags    = 3

	// Common ethtool header flags (ETHTOOL_FLAG_*).
	ethtoolFlagStats = 1 << 2

	// Ethtool bitset attributes (ETHTOOL_A_BITSET_*).
	ethtoolABitsetNomask = 1
	ethtoolABitsetSize   = 2
	ethtoolABitsetValue  = 4

	// Ethtool FEC message and stat attributes (ETHTOOL_A_FEC_* / ETHTOOL_A_FEC_STAT_*).
	ethtoolAFECHeader        = 1
	ethtoolAFECStats         = 5
	ethtoolAFECStatCorrected = 2
	ethtoolAFECStatUncorr    = 3
	ethtoolAFECStatCorrBits  = 4

	// Ethtool STATS message and group attributes (ETHTOOL_A_STATS_*).
	ethtoolAStatsHeader = 2
	ethtoolAStatsGroups = 3
	ethtoolAStatsGrp    = 4

	ethtoolAStatsGrpID   = 2
	ethtoolAStatsGrpStat = 4

	// IEEE 802.3 Ethernet PHY standard stat group and symbol error attribute.
	ethtoolStatsEthPhy         = 0
	ethtoolAStatsEthPhy5SymErr = 0

	// Kernel sentinel indicating an unset or unsupported ethtool counter (ETHTOOL_STAT_NOT_SET).
	ethtoolStatNotSet = math.MaxUint64
)

// ethtoolLinkStats holds the read-only Ethernet PHY and FEC counters fetched from Generic Netlink
// ethtool for one network interface. Unsupported or sentinel readings remain nil.
type ethtoolLinkStats struct {
	PCSSymbolErrors        *uint64
	FECCorrectedBits       *uint64
	FECCorrectedBlocks     *uint64
	FECUncorrectableBlocks *uint64
}

func (s ethtoolLinkStats) hasAny() bool {
	return s.PCSSymbolErrors != nil ||
		s.FECCorrectedBits != nil ||
		s.FECCorrectedBlocks != nil ||
		s.FECUncorrectableBlocks != nil
}

// ethtoolQueryTarget identifies one host Ethernet netdev and its expected sysfs ifindex.
type ethtoolQueryTarget struct {
	netdev  string
	ifindex int
}

type ethtoolStatsFetcher func(sysfsRoot string, targets []ethtoolQueryTarget) map[string]ethtoolLinkStats

type ethtoolNetnsMode int

const (
	ethtoolNetnsUnavailable ethtoolNetnsMode = iota
	ethtoolNetnsSame
	ethtoolNetnsDifferent
)

// ethtoolNetnsOps isolates OS-level netns, interface lookup, and netlink socket calls so the
// coordination and ifindex-verification logic can be unit tested on non-Linux hosts.
type ethtoolNetnsOps struct {
	checkNetns     func() (ethtoolNetnsMode, error)
	runInHostNetns func(fn func() map[string]ethtoolLinkStats) (map[string]ethtoolLinkStats, error)
	lookupIfindex  func(netdev string) (int, error)
	querySocket    func(verified []ethtoolQueryTarget) map[string]ethtoolLinkStats
}

// executeEthtoolQuery deduplicates eligible targets, enters the host network namespace once when
// needed, verifies each netdev's ifindex inside the target namespace, and queries ethtool stats.
// Any netns or socket failure degrades cleanly to an empty result map without error spam.
func executeEthtoolQuery(targets []ethtoolQueryTarget, ops ethtoolNetnsOps) map[string]ethtoolLinkStats {
	eligible := deduplicateEthtoolTargets(targets)
	if len(eligible) == 0 {
		return nil
	}

	mode, err := ops.checkNetns()
	if err != nil || mode == ethtoolNetnsUnavailable {
		return nil
	}

	run := func() map[string]ethtoolLinkStats {
		verified := filterVerifiedEthtoolTargets(eligible, ops.lookupIfindex)
		if len(verified) == 0 {
			return nil
		}
		return ops.querySocket(verified)
	}

	if mode == ethtoolNetnsSame {
		return run()
	}

	res, err := ops.runInHostNetns(run)
	if err != nil {
		return nil
	}
	return res
}

func deduplicateEthtoolTargets(targets []ethtoolQueryTarget) []ethtoolQueryTarget {
	if len(targets) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(targets))
	out := make([]ethtoolQueryTarget, 0, len(targets))
	for _, t := range targets {
		if t.netdev == "" || t.ifindex <= 0 {
			continue
		}
		if _, dup := seen[t.netdev]; dup {
			continue
		}
		seen[t.netdev] = struct{}{}
		out = append(out, t)
	}
	return out
}

func filterVerifiedEthtoolTargets(
	targets []ethtoolQueryTarget,
	lookupIfindex func(string) (int, error),
) []ethtoolQueryTarget {
	if len(targets) == 0 || lookupIfindex == nil {
		return nil
	}
	verified := make([]ethtoolQueryTarget, 0, len(targets))
	for _, t := range targets {
		if t.netdev == "" || t.ifindex <= 0 {
			continue
		}
		idx, err := lookupIfindex(t.netdev)
		if err != nil || idx != t.ifindex {
			continue
		}
		verified = append(verified, t)
	}
	return verified
}

type netlinkErrnoError struct {
	errno int
}

func (e *netlinkErrnoError) Error() string {
	return fmt.Sprintf("netlink error errno=%d", e.errno)
}

type netlinkMessage struct {
	msgType uint16
	flags   uint16
	seq     uint32
	pid     uint32
	payload []byte
}

type netlinkAttr struct {
	attrType uint16
	nested   bool
	payload  []byte
}

func nlAlign(n int) int {
	return (n + 3) &^ 3
}

func appendNLA(dst []byte, attrType uint16, payload []byte) []byte {
	rawLen := nlaHdrLen + len(payload)
	alignedLen := nlAlign(rawLen)
	start := len(dst)
	dst = append(dst, make([]byte, alignedLen)...)
	binary.NativeEndian.PutUint16(dst[start:start+2], uint16(rawLen))
	binary.NativeEndian.PutUint16(dst[start+2:start+4], attrType)
	copy(dst[start+nlaHdrLen:], payload)
	return dst
}

func appendNLAFlag(dst []byte, attrType uint16) []byte {
	return appendNLA(dst, attrType, nil)
}

func appendNLAU32(dst []byte, attrType uint16, v uint32) []byte {
	var b [4]byte
	binary.NativeEndian.PutUint32(b[:], v)
	return appendNLA(dst, attrType, b[:])
}

func appendNLAString(dst []byte, attrType uint16, s string) []byte {
	b := make([]byte, len(s)+1)
	copy(b, s)
	return appendNLA(dst, attrType, b)
}

func appendNLANested(dst []byte, attrType uint16, nestedPayload []byte) []byte {
	return appendNLA(dst, attrType|nlaFNested, nestedPayload)
}

func buildGenlMessage(familyID, flags uint16, seq uint32, cmd, version uint8, attrs []byte) []byte {
	totalLen := nlAlign(nlmsgHdrLen + genlHdrLen + len(attrs))
	buf := make([]byte, totalLen)
	binary.NativeEndian.PutUint32(buf[0:4], uint32(totalLen))
	binary.NativeEndian.PutUint16(buf[4:6], familyID)
	binary.NativeEndian.PutUint16(buf[6:8], flags)
	binary.NativeEndian.PutUint32(buf[8:12], seq)
	binary.NativeEndian.PutUint32(buf[12:16], 0)
	buf[nlmsgHdrLen] = cmd
	buf[nlmsgHdrLen+1] = version
	copy(buf[nlmsgHdrLen+genlHdrLen:], attrs)
	return buf
}

func buildGenlGetFamilyRequest(seq uint32, familyName string) []byte {
	attrs := appendNLAString(nil, ctrlAttrFamilyName, familyName)
	return buildGenlMessage(genlIDCtrl, nlmFRequest, seq, ctrlCmdGetFamily, 1, attrs)
}

func buildEthtoolHeader(devName string, ifindex, flags uint32) []byte {
	var hdr []byte
	if ifindex > 0 {
		hdr = appendNLAU32(hdr, ethtoolAHeaderDevIndex, ifindex)
	} else if devName != "" {
		hdr = appendNLAString(hdr, ethtoolAHeaderDevName, devName)
	}
	if flags != 0 {
		hdr = appendNLAU32(hdr, ethtoolAHeaderFlags, flags)
	}
	return hdr
}

func buildEthtoolFECGetRequest(familyID uint16, seq uint32, devName string, ifindex uint32) []byte {
	hdr := buildEthtoolHeader(devName, ifindex, ethtoolFlagStats)
	attrs := appendNLANested(nil, ethtoolAFECHeader, hdr)
	return buildGenlMessage(familyID, nlmFRequest, seq, ethtoolMsgFECGet, ethtoolGenlVersion, attrs)
}

func buildEthtoolStatsGetRequest(familyID uint16, seq uint32, devName string, ifindex uint32) []byte {
	hdr := buildEthtoolHeader(devName, ifindex, 0)
	var bitset []byte
	bitset = appendNLAFlag(bitset, ethtoolABitsetNomask)
	bitset = appendNLAU32(bitset, ethtoolABitsetSize, 1)
	bitset = appendNLAU32(bitset, ethtoolABitsetValue, uint32(1<<ethtoolStatsEthPhy))

	var attrs []byte
	attrs = appendNLANested(attrs, ethtoolAStatsHeader, hdr)
	attrs = appendNLANested(attrs, ethtoolAStatsGroups, bitset)
	return buildGenlMessage(familyID, nlmFRequest, seq, ethtoolMsgStatsGet, ethtoolGenlVersion, attrs)
}

func parseNetlinkMessages(data []byte) ([]netlinkMessage, error) {
	if len(data) < nlmsgHdrLen {
		return nil, fmt.Errorf("netlink packet too short: %d bytes", len(data))
	}
	var msgs []netlinkMessage
	offset := 0
	for offset < len(data) {
		remaining := len(data) - offset
		if remaining < nlmsgHdrLen {
			return nil, fmt.Errorf("truncated netlink header at offset %d", offset)
		}
		msgLen := int(binary.NativeEndian.Uint32(data[offset : offset+4]))
		if msgLen < nlmsgHdrLen || msgLen > remaining {
			return nil, fmt.Errorf("invalid netlink message length %d (remaining %d)", msgLen, remaining)
		}
		msg := netlinkMessage{
			msgType: binary.NativeEndian.Uint16(data[offset+4 : offset+6]),
			flags:   binary.NativeEndian.Uint16(data[offset+6 : offset+8]),
			seq:     binary.NativeEndian.Uint32(data[offset+8 : offset+12]),
			pid:     binary.NativeEndian.Uint32(data[offset+12 : offset+16]),
			payload: data[offset+nlmsgHdrLen : offset+msgLen],
		}
		msgs = append(msgs, msg)
		step := nlAlign(msgLen)
		if step > remaining {
			break
		}
		offset += step
	}
	return msgs, nil
}

func parseNetlinkAttrs(data []byte) ([]netlinkAttr, error) {
	var attrs []netlinkAttr
	offset := 0
	for offset < len(data) {
		remaining := len(data) - offset
		if remaining < nlaHdrLen {
			return nil, fmt.Errorf("truncated netlink attribute header at offset %d", offset)
		}
		attrLen := int(binary.NativeEndian.Uint16(data[offset : offset+2]))
		rawType := binary.NativeEndian.Uint16(data[offset+2 : offset+4])
		if attrLen < nlaHdrLen || attrLen > remaining {
			return nil, fmt.Errorf("invalid netlink attribute length %d (remaining %d)", attrLen, remaining)
		}
		attrs = append(attrs, netlinkAttr{
			attrType: rawType & nlaTypeMask,
			nested:   (rawType & nlaFNested) != 0,
			payload:  data[offset+nlaHdrLen : offset+attrLen],
		})
		step := nlAlign(attrLen)
		if step > remaining {
			break
		}
		offset += step
	}
	return attrs, nil
}

func checkNetlinkErrorPayload(payload []byte) error {
	if len(payload) < 4 {
		return errors.New("truncated NLMSG_ERROR payload")
	}
	code := int32(binary.NativeEndian.Uint32(payload[0:4]))
	if code == 0 {
		return nil
	}
	if code < 0 {
		code = -code
	}
	return &netlinkErrnoError{errno: int(code)}
}

func parseGenlFamilyID(data []byte, seq uint32) (uint16, error) {
	msgs, err := parseNetlinkMessages(data)
	if err != nil {
		return 0, err
	}
	for _, msg := range msgs {
		if seq != 0 && msg.seq != seq {
			continue
		}
		switch msg.msgType {
		case nlmsgNoop, nlmsgDone:
			continue
		case nlmsgError:
			if err := checkNetlinkErrorPayload(msg.payload); err != nil {
				return 0, err
			}
			continue
		}
		if len(msg.payload) < genlHdrLen {
			return 0, errors.New("truncated generic netlink header")
		}
		attrs, err := parseNetlinkAttrs(msg.payload[genlHdrLen:])
		if err != nil {
			return 0, err
		}
		for _, attr := range attrs {
			if attr.attrType == ctrlAttrFamilyID && len(attr.payload) >= 2 {
				return binary.NativeEndian.Uint16(attr.payload[0:2]), nil
			}
		}
	}
	return 0, errors.New("ethtool generic netlink family ID not found")
}

func decodeEthtoolTotalU64(payload []byte) *uint64 {
	if len(payload) < 8 || len(payload)%8 != 0 {
		return nil
	}
	v := binary.NativeEndian.Uint64(payload[0:8])
	if v == ethtoolStatNotSet {
		return nil
	}
	return &v
}

func parseEthtoolFECReply(data []byte, seq uint32, out *ethtoolLinkStats) error {
	msgs, err := parseNetlinkMessages(data)
	if err != nil {
		return err
	}
	for _, msg := range msgs {
		if seq != 0 && msg.seq != seq {
			continue
		}
		switch msg.msgType {
		case nlmsgNoop, nlmsgDone:
			continue
		case nlmsgError:
			if err := checkNetlinkErrorPayload(msg.payload); err != nil {
				return err
			}
			continue
		}
		if len(msg.payload) < genlHdrLen {
			continue
		}
		topAttrs, err := parseNetlinkAttrs(msg.payload[genlHdrLen:])
		if err != nil {
			return err
		}
		for _, attr := range topAttrs {
			if attr.attrType != ethtoolAFECStats {
				continue
			}
			statAttrs, err := parseNetlinkAttrs(attr.payload)
			if err != nil {
				return err
			}
			for _, sa := range statAttrs {
				switch sa.attrType {
				case ethtoolAFECStatCorrected:
					if v := decodeEthtoolTotalU64(sa.payload); v != nil {
						out.FECCorrectedBlocks = v
					}
				case ethtoolAFECStatUncorr:
					if v := decodeEthtoolTotalU64(sa.payload); v != nil {
						out.FECUncorrectableBlocks = v
					}
				case ethtoolAFECStatCorrBits:
					if v := decodeEthtoolTotalU64(sa.payload); v != nil {
						out.FECCorrectedBits = v
					}
				}
			}
		}
	}
	return nil
}

func parseEthtoolStatsReply(data []byte, seq uint32, out *ethtoolLinkStats) error {
	msgs, err := parseNetlinkMessages(data)
	if err != nil {
		return err
	}
	for _, msg := range msgs {
		if seq != 0 && msg.seq != seq {
			continue
		}
		switch msg.msgType {
		case nlmsgNoop, nlmsgDone:
			continue
		case nlmsgError:
			if err := checkNetlinkErrorPayload(msg.payload); err != nil {
				return err
			}
			continue
		}
		if len(msg.payload) < genlHdrLen {
			continue
		}
		topAttrs, err := parseNetlinkAttrs(msg.payload[genlHdrLen:])
		if err != nil {
			return err
		}
		for _, attr := range topAttrs {
			if attr.attrType != ethtoolAStatsGrp {
				continue
			}
			if err := parseEthtoolStatsGroup(attr.payload, out); err != nil {
				return err
			}
		}
	}
	return nil
}

func parseEthtoolStatsGroup(groupPayload []byte, out *ethtoolLinkStats) error {
	grpAttrs, err := parseNetlinkAttrs(groupPayload)
	if err != nil {
		return err
	}
	var grpID uint32
	hasGrpID := false
	for _, ga := range grpAttrs {
		if ga.attrType == ethtoolAStatsGrpID && len(ga.payload) >= 4 {
			grpID = binary.NativeEndian.Uint32(ga.payload[0:4])
			hasGrpID = true
			break
		}
	}
	if !hasGrpID || grpID != ethtoolStatsEthPhy {
		return nil
	}
	for _, ga := range grpAttrs {
		if ga.attrType != ethtoolAStatsGrpStat {
			continue
		}
		statAttrs, err := parseNetlinkAttrs(ga.payload)
		if err != nil {
			return err
		}
		for _, sa := range statAttrs {
			if sa.attrType == ethtoolAStatsEthPhy5SymErr {
				if v := decodeEthtoolTotalU64(sa.payload); v != nil {
					out.PCSSymbolErrors = v
				}
			}
		}
	}
	return nil
}
