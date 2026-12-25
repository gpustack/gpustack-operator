package detector

import (
	"fmt"
	"math"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gpustack.ai/gpustack/pkg/device"
)

func plantPhysicalPCIAdapter(
	t *testing.T,
	f *sysfsFixture,
	adapter, bdf string,
	numa string,
) string {
	t.Helper()
	f.addPCIDevice(bdf, "pci0000:00", nil, map[string]string{
		"numa_node": numa,
	})
	devRel := f.devPaths[bdf]
	f.mkdir("bus/pci")
	f.symlink("bus/pci", filepath.Join(devRel, "subsystem"))

	rdmaRel := filepath.Join(devRel, "infiniband", adapter)
	f.mkdir(rdmaRel)
	f.symlink(devRel, filepath.Join(rdmaRel, "device"))
	f.symlink(rdmaRel, filepath.Join("class/infiniband", adapter))
	return rdmaRel
}

func plantPhysicalUBAdapter(
	t *testing.T,
	f *sysfsFixture,
	adapter, ubID string,
	numa string,
) (rdmaRel, devRel string) {
	t.Helper()
	devRel = filepath.Join("devices/ub", ubID)
	f.mkdir(devRel)
	if numa != "" {
		f.write(filepath.Join(devRel, "numa_node"), numa)
	}
	f.mkdir("bus/ub")
	f.symlink("bus/ub", filepath.Join(devRel, "subsystem"))

	rdmaRel = filepath.Join(devRel, "infiniband", adapter)
	f.mkdir(rdmaRel)
	f.symlink(devRel, filepath.Join(rdmaRel, "device"))
	f.symlink(rdmaRel, filepath.Join("class/infiniband", adapter))
	return rdmaRel, devRel
}

func plantNetdevUnderDevice(
	t *testing.T,
	f *sysfsFixture,
	devRel, netdev string,
	attrs map[string]string,
) {
	t.Helper()
	ifaceRel := filepath.Join(devRel, "net", netdev)
	f.mkdir(ifaceRel)
	for k, v := range attrs {
		f.write(filepath.Join(ifaceRel, k), v)
	}
	f.symlink(devRel, filepath.Join(ifaceRel, "device"))
	f.symlink(ifaceRel, filepath.Join("class/net", netdev))
}

func TestReadRDMAPortHealthInfiniBandAndRoCEAndUB(t *testing.T) {
	f := newSysfsFixture(t)

	// 1. InfiniBand PCI adapter (mlx5_0, port 1 ACTIVE, port 2 DOWN) with 4-byte word scaling.
	ibRel := plantPhysicalPCIAdapter(t, f, "mlx5_0", "0000:07:00.0", "0")
	p1 := filepath.Join(ibRel, "ports/1")
	f.write(filepath.Join(p1, "state"), "4: ACTIVE")
	f.write(filepath.Join(p1, "phys_state"), "5: LinkUp")
	f.write(filepath.Join(p1, "link_layer"), "InfiniBand")
	f.write(filepath.Join(p1, "rate"), "400 Gb/sec (4X NDR)")
	f.write(filepath.Join(p1, "hw_counters/link_downed"), "3")
	f.write(filepath.Join(p1, "counters/link_downed"), "999") // Lower priority than hw_counters.
	f.write(filepath.Join(p1, "hw_counters/symbol_error_counter"), "12")
	f.write(filepath.Join(p1, "hw_counters/rx_corrected_bits"), "500")
	f.write(filepath.Join(p1, "hw_counters/fec_corrected_blocks"), "25")
	f.write(filepath.Join(p1, "hw_counters/fec_uncorrectable_blocks"), "0")
	f.write(filepath.Join(p1, "hw_counters/port_rcv_errors"), "4")
	f.write(filepath.Join(p1, "counters/port_xmit_discards"), "5")
	f.write(filepath.Join(p1, "counters/excessive_buffer_overrun_errors"), "6")
	f.write(filepath.Join(p1, "hw_counters/np_cnp_sent"), "7")
	f.write(filepath.Join(p1, "hw_counters/rp_cnp_handled"), "8")
	f.write(filepath.Join(p1, "hw_counters/out_of_buffer"), "9")
	f.write(filepath.Join(p1, "hw_counters/port_rcv_data"), "1000")     // x4 = 4000.
	f.write(filepath.Join(p1, "counters_ext/port_xmit_data_64"), "250") // x4 = 1000.

	p2 := filepath.Join(ibRel, "ports/2")
	f.write(filepath.Join(p2, "state"), "1: DOWN")
	f.write(filepath.Join(p2, "phys_state"), "2: Polling")
	f.write(filepath.Join(p2, "link_layer"), "InfiniBand")
	f.write(filepath.Join(p2, "rate"), "200 Gb/sec (4X HDR)")
	// Plant UINT64_MAX, negative, and non-numeric values; all must map to nil.
	f.write(filepath.Join(p2, "hw_counters/link_downed"), strconv.FormatUint(math.MaxUint64, 10))
	f.write(filepath.Join(p2, "counters/link_downed"), "-1")
	f.write(filepath.Join(p2, "hw_counters/port_rcv_errors"), "not-a-number")
	// Overflow on x4 word scaling must not wrap around.
	f.write(filepath.Join(p2, "hw_counters/port_rcv_data"), strconv.FormatUint(math.MaxUint64/2, 10))
	f.write(filepath.Join(p2, "counters/port_xmit_data"), "10") // x4 = 40.

	// 2. RoCEv2 Ethernet PCI adapter (mlx5_1) with host PF priority over VLAN in GID slot 0,
	// Ethernet carrier_down_count + statistics/{rx,tx}_bytes (x1), and ethtool FEC/PHY priority.
	roceRel := plantPhysicalPCIAdapter(t, f, "mlx5_1", "0000:81:00.0", "-1")
	roceDevRel := f.devPaths["0000:81:00.0"]
	plantNetdevUnderDevice(t, f, roceDevRel, "ens1f0", map[string]string{
		"dev_port":            "0",
		"ifindex":             "12",
		"carrier_down_count":  "2",
		"statistics/rx_bytes": "8192",
		"statistics/tx_bytes": "16384",
	})
	rp1 := filepath.Join(roceRel, "ports/1")
	f.write(filepath.Join(rp1, "state"), "4: ACTIVE")
	f.write(filepath.Join(rp1, "phys_state"), "5: LinkUp")
	f.write(filepath.Join(rp1, "link_layer"), "Ethernet")
	f.write(filepath.Join(rp1, "rate"), "100 Gbps")
	// VLAN subinterface in GID slot 0 must NOT shadow host PF ens1f0.
	f.write(filepath.Join(rp1, "gid_attrs/ndevs/0"), "ens1f0.100")
	// Lower-priority sysfs counters overridden by ethtool stats.
	f.write(filepath.Join(rp1, "hw_counters/symbol_error"), "999")
	f.write(filepath.Join(rp1, "hw_counters/fec_corrected_bits"), "888")

	// 3. Ascend UB-bus Host RoCE adapter (hrn5_0) whose netdev was moved by ub-host-device-cni:
	// device/net is absent, so gid_attrs/ndevs/* fallback recovers "ens2" while skipping empty/unreadable slots.
	ubRel, _ := plantPhysicalUBAdapter(t, f, "hrn5_0", "00015", "1")
	ubp1 := filepath.Join(ubRel, "ports/1")
	f.write(filepath.Join(ubp1, "state"), "5: ACTIVE_DEFER")
	f.write(filepath.Join(ubp1, "phys_state"), "5: LinkUp")
	f.write(filepath.Join(ubp1, "link_layer"), "Ethernet")
	f.write(filepath.Join(ubp1, "rate"), "200000 Mb/sec")
	// Slot 0 is empty, slot 1 is a directory (unreadable like EINVAL), slot 2 has "ens2", slot 10 has "ens2.200".
	f.write(filepath.Join(ubp1, "gid_attrs/ndevs/0"), "")
	f.mkdir(filepath.Join(ubp1, "gid_attrs/ndevs/1"))
	f.write(filepath.Join(ubp1, "gid_attrs/ndevs/2"), "ens2")
	f.write(filepath.Join(ubp1, "gid_attrs/ndevs/10"), "ens2.200")
	f.write(filepath.Join(ubp1, "hw_counters/np_cnp_sent"), "11")
	f.write(filepath.Join(ubp1, "hw_counters/out_of_buffer"), "0")

	// 4. Excluded adapters: rxe0 (virtual/parentless), siw0 (prefix), and mlx5_vf0 (SR-IOV VF with physfn).
	f.mkdir("devices/virtual/infiniband/rxe0/ports/1")
	f.symlink("devices/virtual/infiniband/rxe0", "class/infiniband/rxe0")
	f.write("class/infiniband/rxe0/ports/1/state", "4: ACTIVE")

	f.mkdir("devices/virtual/infiniband/siw0/ports/1")
	f.symlink("devices/virtual/infiniband/siw0", "class/infiniband/siw0")
	f.write("class/infiniband/siw0/ports/1/state", "4: ACTIVE")

	vfRel := plantPhysicalPCIAdapter(t, f, "mlx5_vf0", "0000:07:00.1", "0")
	f.symlink(f.devPaths["0000:07:00.0"], filepath.Join(f.devPaths["0000:07:00.1"], "physfn"))
	f.write(filepath.Join(vfRel, "ports/1/state"), "4: ACTIVE")

	var ethtoolSeen []ethtoolQueryTarget
	fetchEthtool := func(_ string, targets []ethtoolQueryTarget) map[string]ethtoolLinkStats {
		ethtoolSeen = append(ethtoolSeen, targets...)
		return map[string]ethtoolLinkStats{
			"ens1f0": {
				PCSSymbolErrors:        u64PtrForTest(15),
				FECCorrectedBits:       u64PtrForTest(777),
				FECCorrectedBlocks:     u64PtrForTest(33),
				FECUncorrectableBlocks: u64PtrForTest(0),
			},
		}
	}

	snap, err := readRDMAPortHealth(f.root, true, fetchEthtool)
	require.NoError(t, err)
	assert.False(t, snap.Timestamp.IsZero())

	// Only physical non-VF adapters remain, sorted deterministically by (Adapter, Port):
	// hrn5_0/1, mlx5_0/1, mlx5_0/2, mlx5_1/1.
	require.Len(t, snap.Ports, 4)
	require.Len(t, snap.Counters, 4)

	// Ethtool targets include only Ethernet ports whose netdev belongs to the RDMA parent device
	// (ens1f0 owns class/net/ens1f0; ens2 was moved out of host sysfs).
	assert.ElementsMatch(t, []ethtoolQueryTarget{
		{netdev: "ens1f0", ifindex: 12},
	}, ethtoolSeen)

	// Verify hrn5_0/1 (UB Host RoCE with container-moved netdev).
	ubInfo := snap.Ports[0]
	ubCnt := snap.Counters[0]
	assert.Equal(t, "hrn5_0", ubInfo.Adapter)
	assert.Equal(t, uint32(1), ubInfo.Port)
	assert.Equal(t, device.RDMABusUB, ubInfo.Bus)
	assert.Equal(t, "00015", ubInfo.AllocationUnit)
	assert.Empty(t, ubInfo.PCIBDF)
	assert.Equal(t, "Ethernet", ubInfo.LinkLayer)
	assert.Equal(t, "ACTIVE_DEFER", ubInfo.State)
	assert.Equal(t, device.RDMAPortStateActiveDefer, ubInfo.StateCode)
	assert.Equal(t, "LinkUp", ubInfo.PhysState)
	require.NotNil(t, ubInfo.RateGbps)
	assert.InDelta(t, 200.0, *ubInfo.RateGbps, 1e-9)
	assert.Equal(t, "ens2", ubInfo.Netdev)
	require.NotNil(t, ubInfo.NUMANode)
	assert.Equal(t, int32(1), *ubInfo.NUMANode)
	assert.Nil(t, ubCnt.LinkDown)
	assert.Nil(t, ubCnt.RxBytes)
	require.NotNil(t, ubCnt.NPCNPSent)
	assert.Equal(t, uint64(11), *ubCnt.NPCNPSent)
	require.NotNil(t, ubCnt.OutOfBuffer)
	assert.Equal(t, uint64(0), *ubCnt.OutOfBuffer)
	assert.Equal(t, []string{device.RDMACounterNPCNPSent, device.RDMACounterOutOfBuffer}, ubCnt.SupportedCounters)
	assert.Equal(t, ubCnt.SupportedCounters, ubInfo.SupportedCounters)

	// Verify mlx5_0/1 (InfiniBand ACTIVE, all 13 counters populated).
	ib1Info := snap.Ports[1]
	ib1Cnt := snap.Counters[1]
	assert.Equal(t, "mlx5_0", ib1Info.Adapter)
	assert.Equal(t, uint32(1), ib1Info.Port)
	assert.Equal(t, device.RDMABusPCI, ib1Info.Bus)
	assert.Equal(t, "0000:07:00.0", ib1Info.PCIBDF)
	assert.Equal(t, "0000:07:00.0", ib1Info.AllocationUnit)
	assert.Equal(t, "ACTIVE", ib1Info.State)
	assert.Equal(t, device.RDMAPortStateActive, ib1Info.StateCode)
	require.NotNil(t, ib1Info.RateGbps)
	assert.InDelta(t, 400.0, *ib1Info.RateGbps, 1e-9)
	require.NotNil(t, ib1Info.NUMANode)
	assert.Equal(t, int32(0), *ib1Info.NUMANode)
	assert.Equal(t, device.AllRDMACounterNames(), ib1Cnt.SupportedCounters)
	assert.Equal(t, uint64(3), *ib1Cnt.LinkDown)
	assert.Equal(t, uint64(12), *ib1Cnt.PCSSymbolErrors)
	assert.Equal(t, uint64(500), *ib1Cnt.FECCorrectedBits)
	assert.Equal(t, uint64(25), *ib1Cnt.FECCorrectedBlocks)
	assert.Equal(t, uint64(0), *ib1Cnt.FECUncorrectableBlocks)
	assert.Equal(t, uint64(4), *ib1Cnt.PortRcvErrors)
	assert.Equal(t, uint64(5), *ib1Cnt.PortXmitDiscards)
	assert.Equal(t, uint64(6), *ib1Cnt.ExcessiveBufferOverrunErrors)
	assert.Equal(t, uint64(7), *ib1Cnt.NPCNPSent)
	assert.Equal(t, uint64(8), *ib1Cnt.RPCNPHandled)
	assert.Equal(t, uint64(9), *ib1Cnt.OutOfBuffer)
	assert.Equal(t, uint64(4000), *ib1Cnt.RxBytes)
	assert.Equal(t, uint64(1000), *ib1Cnt.TxBytes)

	// Verify mlx5_0/2 (InfiniBand DOWN, UINT64_MAX / negative / invalid / overflow -> nil).
	ib2Info := snap.Ports[2]
	ib2Cnt := snap.Counters[2]
	assert.Equal(t, "mlx5_0", ib2Info.Adapter)
	assert.Equal(t, uint32(2), ib2Info.Port)
	assert.Equal(t, "DOWN", ib2Info.State)
	assert.Equal(t, device.RDMAPortStateDown, ib2Info.StateCode)
	assert.Nil(t, ib2Cnt.LinkDown)
	assert.Nil(t, ib2Cnt.PortRcvErrors)
	assert.Nil(t, ib2Cnt.RxBytes)
	require.NotNil(t, ib2Cnt.TxBytes)
	assert.Equal(t, uint64(40), *ib2Cnt.TxBytes)
	assert.Equal(t, []string{device.RDMACounterTxBytes}, ib2Cnt.SupportedCounters)

	// Verify mlx5_1/1 (RoCEv2 Ethernet, numa_node = -1 -> nil, ethtool overrides sysfs, x1 netdev bytes).
	roceInfo := snap.Ports[3]
	roceCnt := snap.Counters[3]
	assert.Equal(t, "mlx5_1", roceInfo.Adapter)
	assert.Equal(t, "ens1f0", roceInfo.Netdev)
	assert.Nil(t, roceInfo.NUMANode)
	require.NotNil(t, roceInfo.RateGbps)
	assert.InDelta(t, 100.0, *roceInfo.RateGbps, 1e-9)
	assert.Equal(t, uint64(2), *roceCnt.LinkDown)
	assert.Equal(t, uint64(15), *roceCnt.PCSSymbolErrors)
	assert.Equal(t, uint64(777), *roceCnt.FECCorrectedBits)
	assert.Equal(t, uint64(33), *roceCnt.FECCorrectedBlocks)
	assert.Equal(t, uint64(0), *roceCnt.FECUncorrectableBlocks)
	assert.Equal(t, uint64(8192), *roceCnt.RxBytes)
	assert.Equal(t, uint64(16384), *roceCnt.TxBytes)
}

func TestReadRDMAPortNetdevResolutionRules(t *testing.T) {
	t.Run("multi-port adapter matches dev_port then phys_port_name", func(t *testing.T) {
		f := newSysfsFixture(t)
		rdmaRel := plantPhysicalPCIAdapter(t, f, "mlx5_0", "0000:1a:00.0", "0")
		devRel := f.devPaths["0000:1a:00.0"]

		// Port 1 matches via dev_port=0; port 2 has no dev_port and matches via phys_port_name=p1.
		plantNetdevUnderDevice(t, f, devRel, "eth_a", map[string]string{"dev_port": "0"})
		plantNetdevUnderDevice(t, f, devRel, "eth_b", map[string]string{"phys_port_name": "p1"})
		f.write(filepath.Join(rdmaRel, "ports/1/state"), "4: ACTIVE")
		f.write(filepath.Join(rdmaRel, "ports/2/state"), "4: ACTIVE")

		ports, err := ReadRDMAPortInfo(f.root)
		require.NoError(t, err)
		require.Len(t, ports, 2)
		assert.Equal(t, "eth_a", ports[0].Netdev)
		assert.Equal(t, "eth_b", ports[1].Netdev)
	})

	t.Run("single-port adapter falls back to sole netdev under device/net", func(t *testing.T) {
		f := newSysfsFixture(t)
		rdmaRel := plantPhysicalPCIAdapter(t, f, "bnxt_re0", "0000:3b:00.0", "0")
		devRel := f.devPaths["0000:3b:00.0"]
		plantNetdevUnderDevice(t, f, devRel, "ens3f0", nil)
		f.write(filepath.Join(rdmaRel, "ports/1/state"), "4: ACTIVE")

		ports, err := ReadRDMAPortInfo(f.root)
		require.NoError(t, err)
		require.Len(t, ports, 1)
		assert.Equal(t, "ens3f0", ports[0].Netdev)
	})

	t.Run("phys_port_name handles both 0-based (p0/p1) and 1-based (p1/p2) adapters when dev_port is ambiguous", func(t *testing.T) {
		f := newSysfsFixture(t)
		rdma1 := plantPhysicalPCIAdapter(t, f, "irdma0", "0000:4b:00.0", "0")
		dev1 := f.devPaths["0000:4b:00.0"]
		plantNetdevUnderDevice(t, f, dev1, "eth_p1", map[string]string{"dev_port": "0", "phys_port_name": "p1"})
		plantNetdevUnderDevice(t, f, dev1, "eth_p2", map[string]string{"dev_port": "0", "phys_port_name": "p2"})
		f.write(filepath.Join(rdma1, "ports/1/state"), "4: ACTIVE")
		f.write(filepath.Join(rdma1, "ports/2/state"), "4: ACTIVE")

		rdma2 := plantPhysicalPCIAdapter(t, f, "irdma1", "0000:4c:00.0", "0")
		dev2 := f.devPaths["0000:4c:00.0"]
		plantNetdevUnderDevice(t, f, dev2, "eth_z0", map[string]string{"dev_port": "0", "phys_port_name": "p0"})
		plantNetdevUnderDevice(t, f, dev2, "eth_z1", map[string]string{"dev_port": "0", "phys_port_name": "p1"})
		f.write(filepath.Join(rdma2, "ports/1/state"), "4: ACTIVE")
		f.write(filepath.Join(rdma2, "ports/2/state"), "4: ACTIVE")

		ports, err := ReadRDMAPortInfo(f.root)
		require.NoError(t, err)
		require.Len(t, ports, 4)
		assert.Equal(t, "eth_p1", ports[0].Netdev)
		assert.Equal(t, "eth_p2", ports[1].Netdev)
		assert.Equal(t, "eth_z0", ports[2].Netdev)
		assert.Equal(t, "eth_z1", ports[3].Netdev)
		assert.Empty(t, ports[0].SupportedCounters)
	})

	t.Run("switchdev representors (pf0vf0/pf0sf0/pf0hpf) are filtered out in favor of physical uplink p0", func(t *testing.T) {
		f := newSysfsFixture(t)
		rdmaRel := plantPhysicalPCIAdapter(t, f, "mlx5_0", "0000:6b:00.0", "0")
		devRel := f.devPaths["0000:6b:00.0"]
		plantNetdevUnderDevice(t, f, devRel, "enp107s0f0_0", map[string]string{"dev_port": "0", "phys_port_name": "pf0vf0"})
		plantNetdevUnderDevice(t, f, devRel, "enp107s0f0_1", map[string]string{"dev_port": "0", "phys_port_name": "pf0sf0"})
		plantNetdevUnderDevice(t, f, devRel, "enp107s0f0_hpf", map[string]string{"dev_port": "0", "phys_port_name": "pf0hpf"})
		plantNetdevUnderDevice(t, f, devRel, "enp107s0f0np0", map[string]string{"dev_port": "0", "phys_port_name": "p0"})
		f.write(filepath.Join(rdmaRel, "ports/1/state"), "4: ACTIVE")

		ports, err := ReadRDMAPortInfo(f.root)
		require.NoError(t, err)
		require.Len(t, ports, 1)
		assert.Equal(t, "enp107s0f0np0", ports[0].Netdev)
	})
}

func TestReadRDMAPortHealthUnrelatedNetdevNameCollision(t *testing.T) {
	f := newSysfsFixture(t)

	// Unrelated PCI management NIC owns class/net/eth0.
	f.addPCIDevice("0000:01:00.0", "pci0000:00", nil, map[string]string{"numa_node": "0"})
	mgmtDevRel := f.devPaths["0000:01:00.0"]
	f.mkdir("bus/pci")
	f.symlink("bus/pci", filepath.Join(mgmtDevRel, "subsystem"))
	plantNetdevUnderDevice(t, f, mgmtDevRel, "eth0", map[string]string{
		"ifindex":             "3",
		"carrier_down_count":  "99",
		"statistics/rx_bytes": "99999",
		"statistics/tx_bytes": "88888",
	})

	// Container-moved UB Host RoCE adapter hrn5_0 has no device/net and reports gid_attrs/ndevs/0 = "eth0".
	ubRel, _ := plantPhysicalUBAdapter(t, f, "hrn5_0", "00016", "0")
	ubp1 := filepath.Join(ubRel, "ports/1")
	f.write(filepath.Join(ubp1, "state"), "4: ACTIVE")
	f.write(filepath.Join(ubp1, "link_layer"), "Ethernet")
	f.write(filepath.Join(ubp1, "gid_attrs/ndevs/0"), "eth0")
	f.write(filepath.Join(ubp1, "hw_counters/np_cnp_sent"), "5")

	ethtoolCalled := false
	fetchEthtool := func(_ string, targets []ethtoolQueryTarget) map[string]ethtoolLinkStats {
		ethtoolCalled = true
		return map[string]ethtoolLinkStats{
			"eth0": {PCSSymbolErrors: u64PtrForTest(123)},
		}
	}

	snap, err := readRDMAPortHealth(f.root, true, fetchEthtool)
	require.NoError(t, err)
	require.Len(t, snap.Ports, 1)
	require.Len(t, snap.Counters, 1)

	// Metadata keeps Netdev == "eth0", but neither ethtool nor unrelated class/net/eth0 counters are read.
	assert.Equal(t, "eth0", snap.Ports[0].Netdev)
	assert.False(t, ethtoolCalled)
	assert.Nil(t, snap.Counters[0].LinkDown)
	assert.Nil(t, snap.Counters[0].PCSSymbolErrors)
	assert.Nil(t, snap.Counters[0].RxBytes)
	assert.Nil(t, snap.Counters[0].TxBytes)
	require.NotNil(t, snap.Counters[0].NPCNPSent)
	assert.Equal(t, uint64(5), *snap.Counters[0].NPCNPSent)
	assert.Equal(t, []string{device.RDMACounterNPCNPSent}, snap.Counters[0].SupportedCounters)
}

func TestReadRDMAPortHealthExcludesUnknownBusAndCustomSoftwareRDMA(t *testing.T) {
	f := newSysfsFixture(t)

	// 1. Unknown-bus adapter (neither pci nor ub) must be excluded.
	unkDevRel := "devices/platform/aux0"
	f.mkdir(unkDevRel)
	f.mkdir("bus/platform")
	f.symlink("bus/platform", filepath.Join(unkDevRel, "subsystem"))
	unkRdmaRel := filepath.Join(unkDevRel, "infiniband/aux_rdma0")
	f.mkdir(unkRdmaRel)
	f.symlink(unkDevRel, filepath.Join(unkRdmaRel, "device"))
	f.symlink(unkRdmaRel, "class/infiniband/aux_rdma0")
	f.write(filepath.Join(unkRdmaRel, "ports/1/state"), "4: ACTIVE")

	// 2. Custom-named software iWARP over a physical PCI NIC must be excluded via node_desc.
	siwRel := plantPhysicalPCIAdapter(t, f, "eth0_siw", "0000:02:00.0", "0")
	f.write(filepath.Join(siwRel, "node_desc"), "Software iWARP stack")
	f.write(filepath.Join(siwRel, "ports/1/state"), "4: ACTIVE")

	// 3. Custom-named Soft-RoCE over a physical PCI NIC must be excluded via node_desc.
	rxeRel := plantPhysicalPCIAdapter(t, f, "eth1_roce", "0000:03:00.0", "0")
	f.write(filepath.Join(rxeRel, "node_desc"), "Soft-RoCE")
	f.write(filepath.Join(rxeRel, "ports/1/state"), "4: ACTIVE")

	// 4. Genuine physical PCI RDMA adapter remains included.
	realRel := plantPhysicalPCIAdapter(t, f, "mlx5_0", "0000:04:00.0", "0")
	f.write(filepath.Join(realRel, "node_desc"), "node-1 mlx5_0")
	f.write(filepath.Join(realRel, "ports/1/state"), "4: ACTIVE")

	snap, err := ReadRDMAPortHealth(f.root)
	require.NoError(t, err)
	require.Len(t, snap.Ports, 1)
	assert.Equal(t, "mlx5_0", snap.Ports[0].Adapter)
}

func TestReadRDMAPortHealthCounterFallbacks(t *testing.T) {
	f := newSysfsFixture(t)
	rdmaRel := plantPhysicalPCIAdapter(t, f, "mlx5_0", "0000:5b:00.0", "0")

	// Port 1 uses phy_symbol_errors and counters/port_rcv_data.
	p1 := filepath.Join(rdmaRel, "ports/1")
	f.write(filepath.Join(p1, "state"), "4: ACTIVE")
	f.write(filepath.Join(p1, "link_layer"), "InfiniBand")
	f.write(filepath.Join(p1, "hw_counters/phy_symbol_errors"), "11")
	f.write(filepath.Join(p1, "hw_counters/pcs_symbol_err"), "99")
	f.write(filepath.Join(p1, "counters/port_rcv_data"), "100")

	// Port 2 falls back to counters/symbol_error and counters/link_downed.
	p2 := filepath.Join(rdmaRel, "ports/2")
	f.write(filepath.Join(p2, "state"), "4: ACTIVE")
	f.write(filepath.Join(p2, "link_layer"), "InfiniBand")
	f.write(filepath.Join(p2, "counters/symbol_error"), "22")
	f.write(filepath.Join(p2, "counters/link_downed"), "3")
	f.write(filepath.Join(p2, "counters/port_rcv_errors"), "4")

	snap, err := ReadRDMAPortHealth(f.root)
	require.NoError(t, err)
	require.Len(t, snap.Counters, 2)

	require.NotNil(t, snap.Counters[0].PCSSymbolErrors)
	assert.Equal(t, uint64(11), *snap.Counters[0].PCSSymbolErrors)
	require.NotNil(t, snap.Counters[0].RxBytes)
	assert.Equal(t, uint64(400), *snap.Counters[0].RxBytes)

	require.NotNil(t, snap.Counters[1].PCSSymbolErrors)
	assert.Equal(t, uint64(22), *snap.Counters[1].PCSSymbolErrors)
	require.NotNil(t, snap.Counters[1].LinkDown)
	assert.Equal(t, uint64(3), *snap.Counters[1].LinkDown)
	require.NotNil(t, snap.Counters[1].PortRcvErrors)
	assert.Equal(t, uint64(4), *snap.Counters[1].PortRcvErrors)
}

func TestReadRDMAPortHealthAllStatesAndRateParsing(t *testing.T) {
	f := newSysfsFixture(t)
	rdmaRel := plantPhysicalPCIAdapter(t, f, "mlx5_0", "0000:05:00.0", "0")

	portDefs := []struct {
		port      int
		state     string
		rate      string
		wantState string
		wantCode  uint32
		wantRate  *float64
	}{
		{port: 1, state: "0: NOP", rate: "", wantState: "UNKNOWN", wantCode: device.RDMAPortStateUnknown},
		{port: 2, state: "1: DOWN", rate: "10000 Mb/sec", wantState: "DOWN", wantCode: device.RDMAPortStateDown, wantRate: f64PtrForTest(10)},
		{port: 3, state: "2: INIT", rate: "25000 Mbps", wantState: "INIT", wantCode: device.RDMAPortStateInit, wantRate: f64PtrForTest(25)},
		{port: 4, state: "3: ARMED", rate: "56.25 Gb/sec (4X FDR)", wantState: "ARMED", wantCode: device.RDMAPortStateArmed, wantRate: f64PtrForTest(56.25)},
		{port: 5, state: "4: ACTIVE", rate: "1.6 Tb/sec", wantState: "ACTIVE", wantCode: device.RDMAPortStateActive, wantRate: f64PtrForTest(1600)},
		{port: 6, state: "5: ACTIVE_DEFER", rate: "bogus", wantState: "ACTIVE_DEFER", wantCode: device.RDMAPortStateActiveDefer},
	}

	for _, pd := range portDefs {
		pRel := filepath.Join(rdmaRel, "ports", fmt.Sprintf("%d", pd.port))
		f.write(filepath.Join(pRel, "state"), pd.state)
		if pd.rate != "" {
			f.write(filepath.Join(pRel, "rate"), pd.rate)
		}
	}

	snap, err := ReadRDMAPortHealth(f.root)
	require.NoError(t, err)
	require.Len(t, snap.Ports, len(portDefs))
	for i, pd := range portDefs {
		assert.Equal(t, pd.wantState, snap.Ports[i].State)
		assert.Equal(t, pd.wantCode, snap.Ports[i].StateCode)
		if pd.wantRate == nil {
			assert.Nil(t, snap.Ports[i].RateGbps)
		} else {
			require.NotNil(t, snap.Ports[i].RateGbps)
			assert.InDelta(t, *pd.wantRate, *snap.Ports[i].RateGbps, 1e-9)
		}
	}
}

func TestReadRDMAPortHealthAbsentInfinibandAndSymlinkEscape(t *testing.T) {
	t.Run("absent class/infiniband returns empty snapshot without error", func(t *testing.T) {
		f := newSysfsFixture(t)
		snap, err := ReadRDMAPortHealth(f.root)
		require.NoError(t, err)
		assert.Empty(t, snap.Ports)
		assert.Empty(t, snap.Counters)
	})

	t.Run("escaping device symlink is skipped safely", func(t *testing.T) {
		f := newSysfsFixture(t)
		outside := t.TempDir()
		f.mkdir("class/infiniband/evil0/ports/1")
		f.symlink(outside, "class/infiniband/evil0/device")
		f.write("class/infiniband/evil0/ports/1/state", "4: ACTIVE")

		snap, err := ReadRDMAPortHealth(f.root)
		require.NoError(t, err)
		assert.Empty(t, snap.Ports)
	})

	t.Run("strict separation of the three FEC counters", func(t *testing.T) {
		f := newSysfsFixture(t)
		rdmaRel := plantPhysicalPCIAdapter(t, f, "mlx5_0", "0000:09:00.0", "0")
		p1 := filepath.Join(rdmaRel, "ports/1")
		f.write(filepath.Join(p1, "state"), "4: ACTIVE")
		f.write(filepath.Join(p1, "link_layer"), "Ethernet")
		f.write(filepath.Join(p1, "hw_counters/fec_corrected_bits"), "12345")

		snap, err := ReadRDMAPortHealth(f.root)
		require.NoError(t, err)
		require.Len(t, snap.Counters, 1)
		c := snap.Counters[0]
		require.NotNil(t, c.FECCorrectedBits)
		assert.Equal(t, uint64(12345), *c.FECCorrectedBits)
		assert.Nil(t, c.FECCorrectedBlocks)
		assert.Nil(t, c.FECUncorrectableBlocks)
		assert.Equal(t, []string{device.RDMACounterFECCorrectedBits}, c.SupportedCounters)
	})
}

func f64PtrForTest(v float64) *float64 {
	return &v
}
