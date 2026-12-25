package detector

import (
	"encoding/binary"
	"errors"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func buildTestNetlinkMsg(msgType, flags uint16, seq, pid uint32, payload []byte) []byte {
	totalLen := nlAlign(nlmsgHdrLen + len(payload))
	buf := make([]byte, totalLen)
	binary.NativeEndian.PutUint32(buf[0:4], uint32(totalLen))
	binary.NativeEndian.PutUint16(buf[4:6], msgType)
	binary.NativeEndian.PutUint16(buf[6:8], flags)
	binary.NativeEndian.PutUint32(buf[8:12], seq)
	binary.NativeEndian.PutUint32(buf[12:16], pid)
	copy(buf[nlmsgHdrLen:], payload)
	return buf
}

func buildTestGenlMsg(familyID, flags uint16, seq uint32, cmd, version uint8, attrs []byte) []byte {
	payload := make([]byte, genlHdrLen+len(attrs))
	payload[0] = cmd
	payload[1] = version
	copy(payload[genlHdrLen:], attrs)
	return buildTestNetlinkMsg(familyID, flags, seq, 0, payload)
}

func buildTestNLA(attrType uint16, payload []byte) []byte {
	rawLen := nlaHdrLen + len(payload)
	alignedLen := nlAlign(rawLen)
	buf := make([]byte, alignedLen)
	binary.NativeEndian.PutUint16(buf[0:2], uint16(rawLen))
	binary.NativeEndian.PutUint16(buf[2:4], attrType)
	copy(buf[nlaHdrLen:], payload)
	return buf
}

func buildTestNLAU16(attrType, v uint16) []byte {
	b := make([]byte, 2)
	binary.NativeEndian.PutUint16(b, v)
	return buildTestNLA(attrType, b)
}

func buildTestNLAU32(attrType uint16, v uint32) []byte {
	b := make([]byte, 4)
	binary.NativeEndian.PutUint32(b, v)
	return buildTestNLA(attrType, b)
}

func buildTestNLAU64Slice(attrType uint16, vals ...uint64) []byte {
	b := make([]byte, 8*len(vals))
	for i, v := range vals {
		binary.NativeEndian.PutUint64(b[i*8:(i+1)*8], v)
	}
	return buildTestNLA(attrType, b)
}

func concatBytes(parts ...[]byte) []byte {
	var out []byte
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

func TestEthtoolNetlinkBuildAndParseGetFamily(t *testing.T) {
	req := buildGenlGetFamilyRequest(7, ethtoolGenlName)
	msgs, err := parseNetlinkMessages(req)
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	assert.Equal(t, uint16(genlIDCtrl), msgs[0].msgType)
	assert.Equal(t, uint16(nlmFRequest), msgs[0].flags)
	assert.Equal(t, uint32(7), msgs[0].seq)
	require.GreaterOrEqual(t, len(msgs[0].payload), genlHdrLen)
	assert.Equal(t, uint8(ctrlCmdGetFamily), msgs[0].payload[0])

	attrs, err := parseNetlinkAttrs(msgs[0].payload[genlHdrLen:])
	require.NoError(t, err)
	require.Len(t, attrs, 1)
	assert.Equal(t, uint16(ctrlAttrFamilyName), attrs[0].attrType)
	assert.Equal(t, "ethtool\x00", string(attrs[0].payload))

	// Parse a valid CTRL_CMD_NEWFAMILY reply containing family ID 31.
	replyAttrs := concatBytes(
		buildTestNLA(ctrlAttrFamilyName, []byte("ethtool\x00")),
		buildTestNLAU16(ctrlAttrFamilyID, 31),
	)
	reply := buildTestGenlMsg(genlIDCtrl, 0, 7, 1, 1, replyAttrs)
	id, err := parseGenlFamilyID(reply, 7)
	require.NoError(t, err)
	assert.Equal(t, uint16(31), id)

	// Parse NLMSG_ERROR (-ENOENT).
	errPayload := make([]byte, 4)
	neg := int32(-2)
	binary.NativeEndian.PutUint32(errPayload, uint32(neg))
	errReply := buildTestNetlinkMsg(nlmsgError, 0, 7, 0, errPayload)
	_, err = parseGenlFamilyID(errReply, 7)
	require.Error(t, err)
	var nlErr *netlinkErrnoError
	require.ErrorAs(t, err, &nlErr)
	assert.Equal(t, 2, nlErr.errno)
}

func TestEthtoolNetlinkBuildAndParseFEC(t *testing.T) {
	req := buildEthtoolFECGetRequest(31, 11, "eth0", 5)
	msgs, err := parseNetlinkMessages(req)
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	assert.Equal(t, uint16(31), msgs[0].msgType)
	assert.Equal(t, uint32(11), msgs[0].seq)
	assert.Equal(t, uint8(ethtoolMsgFECGet), msgs[0].payload[0])
	assert.Equal(t, uint8(ethtoolGenlVersion), msgs[0].payload[1])

	topAttrs, err := parseNetlinkAttrs(msgs[0].payload[genlHdrLen:])
	require.NoError(t, err)
	require.Len(t, topAttrs, 1)
	assert.Equal(t, uint16(ethtoolAFECHeader), topAttrs[0].attrType)
	assert.True(t, topAttrs[0].nested)

	hdrAttrs, err := parseNetlinkAttrs(topAttrs[0].payload)
	require.NoError(t, err)
	var gotIfindex, gotFlags uint32
	for _, a := range hdrAttrs {
		switch a.attrType {
		case ethtoolAHeaderDevIndex:
			gotIfindex = binary.NativeEndian.Uint32(a.payload)
		case ethtoolAHeaderFlags:
			gotFlags = binary.NativeEndian.Uint32(a.payload)
		}
	}
	assert.Equal(t, uint32(5), gotIfindex)
	assert.Equal(t, uint32(ethtoolFlagStats), gotFlags)

	cases := []struct {
		name           string
		statAttrs      []byte
		wantBits       *uint64
		wantBlocks     *uint64
		wantUncorr     *uint64
		wantErr        bool
		rawReply       []byte
		expectedReqSeq uint32
	}{
		{
			name: "multi-lane totals with zero and non-zero distinct FEC counters",
			statAttrs: concatBytes(
				buildTestNLAU64Slice(ethtoolAFECStatCorrected, 120, 30, 30, 30, 30),
				buildTestNLAU64Slice(ethtoolAFECStatUncorr, 0, 0, 0, 0, 0),
				buildTestNLAU64Slice(ethtoolAFECStatCorrBits, 98765, 20000, 20000, 20000, 38765),
			),
			wantBlocks:     u64PtrForTest(120),
			wantUncorr:     u64PtrForTest(0),
			wantBits:       u64PtrForTest(98765),
			expectedReqSeq: 11,
		},
		{
			name: "UINT64_MAX sentinel maps to nil while valid zero stays zero",
			statAttrs: concatBytes(
				buildTestNLAU64Slice(ethtoolAFECStatCorrected, math.MaxUint64),
				buildTestNLAU64Slice(ethtoolAFECStatUncorr, 0),
				buildTestNLAU64Slice(ethtoolAFECStatCorrBits, math.MaxUint64, 10),
			),
			wantBlocks:     nil,
			wantUncorr:     u64PtrForTest(0),
			wantBits:       nil,
			expectedReqSeq: 11,
		},
		{
			name:           "empty FEC stats nest leaves all fields nil",
			statAttrs:      nil,
			wantBlocks:     nil,
			wantUncorr:     nil,
			wantBits:       nil,
			expectedReqSeq: 11,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reply := tc.rawReply
			if reply == nil {
				body := buildTestNLA(ethtoolAFECStats|nlaFNested, tc.statAttrs)
				reply = buildTestGenlMsg(31, 0, tc.expectedReqSeq, ethtoolMsgFECGet, ethtoolGenlVersion, body)
			}
			var stats ethtoolLinkStats
			err := parseEthtoolFECReply(reply, tc.expectedReqSeq, &stats)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantBits, stats.FECCorrectedBits)
			assert.Equal(t, tc.wantBlocks, stats.FECCorrectedBlocks)
			assert.Equal(t, tc.wantUncorr, stats.FECUncorrectableBlocks)
		})
	}
}

func TestEthtoolNetlinkBuildAndParseStatsETHPHY(t *testing.T) {
	req := buildEthtoolStatsGetRequest(31, 22, "enp7s0f0", 0)
	msgs, err := parseNetlinkMessages(req)
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	assert.Equal(t, uint8(ethtoolMsgStatsGet), msgs[0].payload[0])

	topAttrs, err := parseNetlinkAttrs(msgs[0].payload[genlHdrLen:])
	require.NoError(t, err)
	var sawHeader, sawGroups bool
	for _, a := range topAttrs {
		switch a.attrType {
		case ethtoolAStatsHeader:
			sawHeader = true
			hdrAttrs, herr := parseNetlinkAttrs(a.payload)
			require.NoError(t, herr)
			require.Len(t, hdrAttrs, 1)
			assert.Equal(t, uint16(ethtoolAHeaderDevName), hdrAttrs[0].attrType)
			assert.Equal(t, "enp7s0f0\x00", string(hdrAttrs[0].payload))
		case ethtoolAStatsGroups:
			sawGroups = true
			assert.True(t, a.nested)
			bsAttrs, berr := parseNetlinkAttrs(a.payload)
			require.NoError(t, berr)
			var sawNomask, sawSize, sawValue bool
			for _, ba := range bsAttrs {
				switch ba.attrType {
				case ethtoolABitsetNomask:
					sawNomask = true
				case ethtoolABitsetSize:
					sawSize = true
					assert.Equal(t, uint32(1), binary.NativeEndian.Uint32(ba.payload))
				case ethtoolABitsetValue:
					sawValue = true
					assert.Equal(t, uint32(1<<ethtoolStatsEthPhy), binary.NativeEndian.Uint32(ba.payload))
				}
			}
			assert.True(t, sawNomask && sawSize && sawValue)
		}
	}
	assert.True(t, sawHeader)
	assert.True(t, sawGroups)

	// Build a reply containing two groups: non-PHY (MAC, group ID 1) and PHY (group ID 0).
	macGrp := buildTestNLA(ethtoolAStatsGrp|nlaFNested, concatBytes(
		buildTestNLAU32(ethtoolAStatsGrpID, 1),
		buildTestNLA(ethtoolAStatsGrpStat|nlaFNested, buildTestNLAU64Slice(0, 99999)),
	))
	phyGrp := buildTestNLA(ethtoolAStatsGrp|nlaFNested, concatBytes(
		buildTestNLAU32(ethtoolAStatsGrpID, ethtoolStatsEthPhy),
		buildTestNLA(ethtoolAStatsGrpStat|nlaFNested, buildTestNLAU64Slice(ethtoolAStatsEthPhy5SymErr, 42)),
	))
	reply := concatBytes(
		buildTestGenlMsg(31, nlmFMulti, 22, ethtoolMsgStatsGet, ethtoolGenlVersion, concatBytes(macGrp, phyGrp)),
		buildTestNetlinkMsg(nlmsgDone, nlmFMulti, 22, 0, nil),
	)

	var stats ethtoolLinkStats
	err = parseEthtoolStatsReply(reply, 22, &stats)
	require.NoError(t, err)
	require.NotNil(t, stats.PCSSymbolErrors)
	assert.Equal(t, uint64(42), *stats.PCSSymbolErrors)

	// UINT64_MAX in PHY symbol errors must remain nil.
	phyMaxGrp := buildTestNLA(ethtoolAStatsGrp|nlaFNested, concatBytes(
		buildTestNLAU32(ethtoolAStatsGrpID, ethtoolStatsEthPhy),
		buildTestNLA(ethtoolAStatsGrpStat|nlaFNested, buildTestNLAU64Slice(ethtoolAStatsEthPhy5SymErr, math.MaxUint64)),
	))
	maxReply := buildTestGenlMsg(31, 0, 23, ethtoolMsgStatsGet, ethtoolGenlVersion, phyMaxGrp)
	var maxStats ethtoolLinkStats
	require.NoError(t, parseEthtoolStatsReply(maxReply, 23, &maxStats))
	assert.Nil(t, maxStats.PCSSymbolErrors)

	// Valid zero stays non-nil 0.
	phyZeroGrp := buildTestNLA(ethtoolAStatsGrp|nlaFNested, concatBytes(
		buildTestNLAU32(ethtoolAStatsGrpID, ethtoolStatsEthPhy),
		buildTestNLA(ethtoolAStatsGrpStat|nlaFNested, buildTestNLAU64Slice(ethtoolAStatsEthPhy5SymErr, 0)),
	))
	zeroReply := buildTestGenlMsg(31, 0, 24, ethtoolMsgStatsGet, ethtoolGenlVersion, phyZeroGrp)
	var zeroStats ethtoolLinkStats
	require.NoError(t, parseEthtoolStatsReply(zeroReply, 24, &zeroStats))
	require.NotNil(t, zeroStats.PCSSymbolErrors)
	assert.Equal(t, uint64(0), *zeroStats.PCSSymbolErrors)
	// Parse NLMSG_ERROR (-EOPNOTSUPP = -95) on FEC and Stats replies.
	eopPayload := make([]byte, 4)
	eopCode := int32(-95)
	binary.NativeEndian.PutUint32(eopPayload, uint32(eopCode))
	eopReply := buildTestNetlinkMsg(nlmsgError, 0, 25, 0, eopPayload)
	var errStats ethtoolLinkStats
	err = parseEthtoolFECReply(eopReply, 25, &errStats)
	var fecErr *netlinkErrnoError
	require.ErrorAs(t, err, &fecErr)
	assert.Equal(t, 95, fecErr.errno)
	assert.False(t, errStats.hasAny())

	err = parseEthtoolStatsReply(eopReply, 25, &errStats)
	var statsErr *netlinkErrnoError
	require.ErrorAs(t, err, &statsErr)
	assert.Equal(t, 95, statsErr.errno)
}

func TestEthtoolNetlinkMalformedFramesRejected(t *testing.T) {
	cases := []struct {
		name string
		raw  []byte
	}{
		{name: "truncated header", raw: []byte{1, 2, 3}},
		{name: "length smaller than header", raw: func() []byte {
			b := make([]byte, 16)
			binary.NativeEndian.PutUint32(b[0:4], 8)
			return b
		}()},
		{name: "length exceeds packet", raw: func() []byte {
			b := make([]byte, 16)
			binary.NativeEndian.PutUint32(b[0:4], 64)
			return b
		}()},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := parseNetlinkMessages(tc.raw)
			assert.Error(t, err)
		})
	}

	// Malformed NLA with length < 4.
	badNLA := make([]byte, 4)
	binary.NativeEndian.PutUint16(badNLA[0:2], 2)
	_, err := parseNetlinkAttrs(badNLA)
	assert.Error(t, err)
}

func TestEthtoolNetnsAndIfindexVerification(t *testing.T) {
	t.Run("same netns verifies ifindex and skips mismatched or missing netdevs", func(t *testing.T) {
		var queried []ethtoolQueryTarget
		setnsCalled := false
		ops := ethtoolNetnsOps{
			checkNetns: func() (ethtoolNetnsMode, error) {
				return ethtoolNetnsSame, nil
			},
			runInHostNetns: func(fn func() map[string]ethtoolLinkStats) (map[string]ethtoolLinkStats, error) {
				setnsCalled = true
				return fn(), nil
			},
			lookupIfindex: func(name string) (int, error) {
				switch name {
				case "eth0":
					return 4, nil
				case "eth1":
					return 99, nil // Mismatched ifindex.
				default:
					return 0, errors.New("no such network interface")
				}
			},
			querySocket: func(verified []ethtoolQueryTarget) map[string]ethtoolLinkStats {
				queried = append(queried, verified...)
				return map[string]ethtoolLinkStats{
					"eth0": {PCSSymbolErrors: u64PtrForTest(7)},
				}
			},
		}

		targets := []ethtoolQueryTarget{
			{netdev: "eth0", ifindex: 4},
			{netdev: "eth1", ifindex: 5},   // Mismatch -> must be skipped.
			{netdev: "ens10", ifindex: 10}, // Moved to container netns -> missing -> skipped.
			{netdev: "ens11", ifindex: 0},  // Missing sysfs ifindex -> skipped.
			{netdev: "eth0", ifindex: 4},   // Duplicate -> deduplicated.
			{netdev: "", ifindex: 1},       // Empty netdev -> skipped.
		}

		got := executeEthtoolQuery(targets, ops)
		assert.False(t, setnsCalled)
		require.Equal(t, []ethtoolQueryTarget{{netdev: "eth0", ifindex: 4}}, queried)
		require.Contains(t, got, "eth0")
		require.NotNil(t, got["eth0"].PCSSymbolErrors)
		assert.Equal(t, uint64(7), *got["eth0"].PCSSymbolErrors)
	})

	t.Run("different netns batches setns once and verifies ifindex inside host netns", func(t *testing.T) {
		inHostNetns := false
		setnsCount := 0
		var queried []ethtoolQueryTarget
		ops := ethtoolNetnsOps{
			checkNetns: func() (ethtoolNetnsMode, error) {
				return ethtoolNetnsDifferent, nil
			},
			runInHostNetns: func(fn func() map[string]ethtoolLinkStats) (map[string]ethtoolLinkStats, error) {
				setnsCount++
				inHostNetns = true
				defer func() { inHostNetns = false }()
				return fn(), nil
			},
			lookupIfindex: func(name string) (int, error) {
				if !inHostNetns {
					return 0, errors.New("lookupIfindex called before entering host netns")
				}
				if name == "eth0" {
					return 4, nil
				}
				return 0, errors.New("not found")
			},
			querySocket: func(verified []ethtoolQueryTarget) map[string]ethtoolLinkStats {
				require.True(t, inHostNetns)
				queried = append(queried, verified...)
				return map[string]ethtoolLinkStats{
					"eth0": {FECCorrectedBlocks: u64PtrForTest(3)},
				}
			},
		}

		got := executeEthtoolQuery([]ethtoolQueryTarget{
			{netdev: "eth0", ifindex: 4},
			{netdev: "ens1", ifindex: 8},
		}, ops)
		assert.Equal(t, 1, setnsCount)
		assert.Equal(t, []ethtoolQueryTarget{{netdev: "eth0", ifindex: 4}}, queried)
		require.NotNil(t, got["eth0"].FECCorrectedBlocks)
		assert.Equal(t, uint64(3), *got["eth0"].FECCorrectedBlocks)
	})

	t.Run("setns EPERM or unreadable netns degrades cleanly to empty map", func(t *testing.T) {
		socketCalled := false
		opsEperm := ethtoolNetnsOps{
			checkNetns: func() (ethtoolNetnsMode, error) {
				return ethtoolNetnsDifferent, nil
			},
			runInHostNetns: func(func() map[string]ethtoolLinkStats) (map[string]ethtoolLinkStats, error) {
				return nil, errors.New("operation not permitted")
			},
			lookupIfindex: func(string) (int, error) { return 4, nil },
			querySocket: func([]ethtoolQueryTarget) map[string]ethtoolLinkStats {
				socketCalled = true
				return nil
			},
		}
		got := executeEthtoolQuery([]ethtoolQueryTarget{{netdev: "eth0", ifindex: 4}}, opsEperm)
		assert.Empty(t, got)
		assert.False(t, socketCalled)

		opsUnreadable := ethtoolNetnsOps{
			checkNetns: func() (ethtoolNetnsMode, error) {
				return ethtoolNetnsUnavailable, errors.New("permission denied")
			},
			runInHostNetns: opsEperm.runInHostNetns,
			lookupIfindex:  opsEperm.lookupIfindex,
			querySocket:    opsEperm.querySocket,
		}
		got = executeEthtoolQuery([]ethtoolQueryTarget{{netdev: "eth0", ifindex: 4}}, opsUnreadable)
		assert.Empty(t, got)
		assert.False(t, socketCalled)
	})
}

func TestEthtoolQueryEmptyTargetsNoOp(t *testing.T) {
	assert.Empty(t, queryEthtoolLinkStats("", nil))
	assert.Empty(t, queryEthtoolLinkStats("", []ethtoolQueryTarget{{netdev: "", ifindex: 0}}))
}

func u64PtrForTest(v uint64) *uint64 {
	return &v
}
