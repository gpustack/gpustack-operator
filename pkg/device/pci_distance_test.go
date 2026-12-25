package device

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

type pciFixtureDevice struct {
	bdf      string
	relPath  string // relative to <sysfsRoot>/devices, ending in bdf.
	numaNode string // empty omits numa_node file.
}

func buildPCISysfsFixture(t *testing.T, devices []pciFixtureDevice) string {
	t.Helper()
	root := t.TempDir()
	busDir := filepath.Join(root, "bus", "pci", "devices")
	require.NoError(t, os.MkdirAll(busDir, 0o755))

	for _, dev := range devices {
		fullDevDir := filepath.Join(root, "devices", filepath.FromSlash(dev.relPath))
		require.NoError(t, os.MkdirAll(fullDevDir, 0o755))
		if dev.numaNode != "" {
			require.NoError(t, os.WriteFile(filepath.Join(fullDevDir, "numa_node"), []byte(dev.numaNode+"\n"), 0o600))
		}
		relTarget, err := filepath.Rel(busDir, fullDevDir)
		require.NoError(t, err)
		require.NoError(t, os.Symlink(relTarget, filepath.Join(busDir, dev.bdf)))
	}
	return root
}

func TestGetPCIDeviceDistanceAt(t *testing.T) {
	root := buildPCISysfsFixture(t, []pciFixtureDevice{
		// Directly attached to root complex pci0000:00 (no bridges).
		{bdf: "0000:00:10.0", relPath: "pci0000:00/0000:00:10.0", numaNode: "0"},
		{bdf: "0000:00:11.0", relPath: "pci0000:00/0000:00:11.0", numaNode: "0"},

		// Behind a single bridge 0000:00:01.0 -> PIX with each other, PHB with 0000:00:10.0 and 0000:02:00.0.
		{bdf: "0000:01:00.0", relPath: "pci0000:00/0000:00:01.0/0000:01:00.0", numaNode: "0"},
		{bdf: "0000:01:00.1", relPath: "pci0000:00/0000:00:01.0/0000:01:00.1", numaNode: "0"},

		// Behind a distinct root port 0000:00:02.0 under the same root complex pci0000:00 -> PHB with 0000:01:00.0.
		{bdf: "0000:02:00.0", relPath: "pci0000:00/0000:00:02.0/0000:02:00.0", numaNode: "0"},

		// Behind a multi-level PCIe switch under 0000:00:03.0 -> upstream 0000:03:00.0 -> downstream ports 0000:04:01.0 and 0000:04:02.0.
		{bdf: "0000:05:00.0", relPath: "pci0000:00/0000:00:03.0/0000:03:00.0/0000:04:01.0/0000:05:00.0", numaNode: "0"},
		{bdf: "0000:05:00.1", relPath: "pci0000:00/0000:00:03.0/0000:03:00.0/0000:04:01.0/0000:05:00.1", numaNode: "0"},
		{bdf: "0000:06:00.0", relPath: "pci0000:00/0000:00:03.0/0000:03:00.0/0000:04:02.0/0000:06:00.0", numaNode: "0"},

		// Another root complex pci0000:40 on the same NUMA node 0 -> NODE with pci0000:00 devices.
		{bdf: "0000:41:00.0", relPath: "pci0000:40/0000:40:01.0/0000:41:00.0", numaNode: "0"},

		// Another root complex pci0000:80 on NUMA node 1 -> SYS with NUMA 0 devices.
		{bdf: "0000:81:00.0", relPath: "pci0000:80/0000:80:01.0/0000:81:00.0", numaNode: "1"},

		// Another root complex pci0000:c0 with unknown (-1), missing, and unparseable NUMA -> SYS across root complexes.
		{bdf: "0000:c1:00.0", relPath: "pci0000:c0/0000:c0:01.0/0000:c1:00.0", numaNode: "-1"},
		{bdf: "0000:c2:00.0", relPath: "pci0000:c0/0000:c0:02.0/0000:c2:00.0", numaNode: ""},
		{bdf: "0000:c3:00.0", relPath: "pci0000:c0/0000:c0:03.0/0000:c3:00.0", numaNode: "not-a-number"},
		// Distinct root complex pci0000:f0 also reporting numa_node -1 -> SYS against pci0000:c0 (never NODE).
		{bdf: "0000:f1:00.0", relPath: "pci0000:f0/0000:f0:01.0/0000:f1:00.0", numaNode: "-1"},
	})

	// Add a symlink that attempts to escape sysfsRoot.
	outsideDir := t.TempDir()
	outsideDev := filepath.Join(outsideDir, "devices", "pci0000:00", "0000:00:01.0", "0000:e1:00.0")
	require.NoError(t, os.MkdirAll(outsideDev, 0o755))
	require.NoError(t, os.Symlink(outsideDev, filepath.Join(root, "bus", "pci", "devices", "0000:e1:00.0")))

	// Add a device under a non-PCI path without any pciDDDD:BB root complex segment.
	nonPCIDev := filepath.Join(root, "devices", "virtual", "0000:e2:00.0")
	require.NoError(t, os.MkdirAll(nonPCIDev, 0o755))
	require.NoError(t, os.Symlink(nonPCIDev, filepath.Join(root, "bus", "pci", "devices", "0000:e2:00.0")))

	// Add a device whose numa_node file exceeds the 64 KiB read cap.
	oversizedDev := filepath.Join(root, "devices", "pci0000:d0", "0000:d0:01.0", "0000:d1:00.0")
	require.NoError(t, os.MkdirAll(oversizedDev, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(oversizedDev, "numa_node"), []byte(strings.Repeat("0", 70*1024)), 0o600))
	require.NoError(t, os.Symlink(oversizedDev, filepath.Join(root, "bus", "pci", "devices", "0000:d1:00.0")))

	cases := []struct {
		name string
		bdfA string
		bdfB string
		want TopologyDistance
	}{
		{name: "self canonical", bdfA: "0000:01:00.0", bdfB: "0000:01:00.0", want: TopologyDistanceSelf},
		{name: "self unnormalized equivalence", bdfA: "01:00", bdfB: "00000000:01:00.0", want: TopologyDistanceSelf},
		{name: "PIX single shared bridge", bdfA: "0000:01:00.0", bdfB: "0000:01:00.1", want: TopologyDistancePIX},
		{name: "PIX identical multi-bridge chain", bdfA: "0000:05:00.0", bdfB: "0000:05:00.1", want: TopologyDistancePIX},
		{name: "PXB across two downstream switch ports", bdfA: "0000:05:00.0", bdfB: "0000:06:00.0", want: TopologyDistancePXB},
		{name: "PHB directly attached to root complex", bdfA: "0000:00:10.0", bdfB: "0000:00:11.0", want: TopologyDistancePHB},
		{name: "PHB direct device vs bridged device on same root complex", bdfA: "0000:00:10.0", bdfB: "0000:01:00.0", want: TopologyDistancePHB},
		{name: "PHB distinct root ports on same root complex", bdfA: "0000:01:00.0", bdfB: "0000:02:00.0", want: TopologyDistancePHB},
		{name: "NODE different root complexes same NUMA", bdfA: "0000:01:00.0", bdfB: "0000:41:00.0", want: TopologyDistanceNode},
		{name: "SYS different NUMA nodes", bdfA: "0000:01:00.0", bdfB: "0000:81:00.0", want: TopologyDistanceSys},
		{name: "SYS different root complex with numa_node -1", bdfA: "0000:01:00.0", bdfB: "0000:c1:00.0", want: TopologyDistanceSys},
		{name: "SYS different root complexes both with numa_node -1", bdfA: "0000:c1:00.0", bdfB: "0000:f1:00.0", want: TopologyDistanceSys},
		{name: "SYS different root complex with missing numa_node", bdfA: "0000:01:00.0", bdfB: "0000:c2:00.0", want: TopologyDistanceSys},
		{name: "SYS different root complex with unparseable numa_node", bdfA: "0000:01:00.0", bdfB: "0000:c3:00.0", want: TopologyDistanceSys},
		{name: "SYS oversized numa_node capped and treated as unknown", bdfA: "0000:01:00.0", bdfB: "0000:d1:00.0", want: TopologyDistanceSys},
		{name: "PHB same root complex even when numa_node is -1", bdfA: "0000:c1:00.0", bdfB: "0000:c2:00.0", want: TopologyDistancePHB},
		{name: "UNK invalid BDF", bdfA: "not-a-bdf", bdfB: "0000:01:00.0", want: TopologyDistanceUnknown},
		{name: "UNK nonexistent BDF", bdfA: "0000:01:00.0", bdfB: "0000:fe:00.0", want: TopologyDistanceUnknown},
		{name: "UNK symlink escape rejected", bdfA: "0000:01:00.0", bdfB: "0000:e1:00.0", want: TopologyDistanceUnknown},
		{name: "UNK missing pci root complex segment", bdfA: "0000:01:00.0", bdfB: "0000:e2:00.0", want: TopologyDistanceUnknown},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotAB := GetPCIDeviceDistanceAt(root, tc.bdfA, tc.bdfB)
			if gotAB != tc.want {
				t.Errorf("GetPCIDeviceDistanceAt(%q, %q) = %s (%d), want %s (%d)",
					tc.bdfA, tc.bdfB, gotAB, gotAB, tc.want, tc.want)
			}
			gotBA := GetPCIDeviceDistanceAt(root, tc.bdfB, tc.bdfA)
			if gotBA != tc.want {
				t.Errorf("GetPCIDeviceDistanceAt(%q, %q) symmetric = %s (%d), want %s (%d)",
					tc.bdfB, tc.bdfA, gotBA, gotBA, tc.want, tc.want)
			}
		})
	}

	t.Run("missing or empty sysfs root returns UNK for distinct BDFs", func(t *testing.T) {
		if got := GetPCIDeviceDistanceAt("", "0000:01:00.0", "0000:01:00.1"); got != TopologyDistanceUnknown {
			t.Errorf("empty root got %s, want UNK", got)
		}
		if got := GetPCIDeviceDistanceAt(filepath.Join(root, "does-not-exist"), "0000:01:00.0", "0000:01:00.1"); got != TopologyDistanceUnknown {
			t.Errorf("missing root got %s, want UNK", got)
		}
	})
}

func TestComputeGPUNICDistancesAt(t *testing.T) {
	root := buildPCISysfsFixture(t, []pciFixtureDevice{
		{bdf: "0000:01:00.0", relPath: "pci0000:00/0000:00:01.0/0000:01:00.0", numaNode: "0"},
		{bdf: "0000:01:00.1", relPath: "pci0000:00/0000:00:01.0/0000:01:00.1", numaNode: "0"},
		{bdf: "0000:41:00.0", relPath: "pci0000:40/0000:40:01.0/0000:41:00.0", numaNode: "0"},
		{bdf: "0000:81:00.0", relPath: "pci0000:80/0000:80:01.0/0000:81:00.0", numaNode: "1"},
	})

	gpus := []string{"0000:01:00.0", "0000:81:00.0", "invalid"}
	nics := []string{"0000:01:00.1", "0000:41:00.0", "0000:81:00.0", ""}

	got := ComputeGPUNICDistancesAt(root, gpus, nics)
	require.Len(t, got, len(gpus))
	for i, gpu := range gpus {
		require.Len(t, got[i], len(nics))
		for j, nic := range nics {
			want := GetPCIDeviceDistanceAt(root, gpu, nic)
			if got[i][j] != want {
				t.Errorf("[%d][%d] (%q, %q) = %s, want %s", i, j, gpu, nic, got[i][j], want)
			}
		}
	}

	if empty := ComputeGPUNICDistancesAt(root, nil, nics); len(empty) != 0 {
		t.Errorf("empty gpus got %v, want empty", empty)
	}
	if emptyRoot := ComputeGPUNICDistancesAt("", gpus, nics); len(emptyRoot) != len(gpus) || emptyRoot[0][0] != TopologyDistanceUnknown {
		t.Errorf("empty root got %v, want UNK matrix", emptyRoot)
	}
}

func TestGetPCIDeviceDistanceDefault(t *testing.T) {
	if got := GetPCIDeviceDistance("0000:01:00.0", "01:00"); got != TopologyDistanceSelf {
		t.Errorf("same BDF got %s, want SELF", got)
	}
	if got := GetPCIDeviceDistance("bad", "0000:01:00.0"); got != TopologyDistanceUnknown {
		t.Errorf("invalid BDF got %s, want UNK", got)
	}
	if got := GetPCIDeviceDistance("0000:fe:1f.7", "0000:ff:1f.7"); got != TopologyDistanceUnknown {
		t.Errorf("nonexistent BDFs got %s, want UNK", got)
	}
	if empty := ComputeGPUNICDistances(nil, []string{"0000:01:00.0"}); len(empty) != 0 {
		t.Errorf("empty gpus got %v, want empty", empty)
	}
	matrix := ComputeGPUNICDistances([]string{"0000:01:00.0"}, []string{"01:00.0", "bad"})
	require.Len(t, matrix, 1)
	require.Len(t, matrix[0], 2)
	if matrix[0][0] != TopologyDistanceSelf || matrix[0][1] != TopologyDistanceUnknown {
		t.Errorf("ComputeGPUNICDistances got %v, want [[SELF UNK]]", matrix)
	}
}

func TestMapPCIeHopsToDistance(t *testing.T) {
	cases := []struct {
		name         string
		hops         uint64
		numaA, numaB string
		want         TopologyDistance
	}{
		{name: "cross NUMA always SYS", hops: 1, numaA: "0", numaB: "1", want: TopologyDistanceSys},
		{name: "1 hop same NUMA is PIX", hops: 1, numaA: "0", numaB: "0", want: TopologyDistancePIX},
		{name: "2 hops same NUMA is PXB", hops: 2, numaA: "0", numaB: "0", want: TopologyDistancePXB},
		{name: "3 hops same NUMA is PHB", hops: 3, numaA: "0", numaB: "0", want: TopologyDistancePHB},
		{name: "more than 3 hops same NUMA is NODE", hops: 4, numaA: "0", numaB: "0", want: TopologyDistanceNode},
		{name: "more than 3 hops unknown NUMA is SYS", hops: 4, numaA: "", numaB: "", want: TopologyDistanceSys},
		{name: "zero hops is UNK", hops: 0, numaA: "0", numaB: "0", want: TopologyDistanceUnknown},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := MapPCIeHopsToDistance(tc.hops, tc.numaA, tc.numaB); got != tc.want {
				t.Errorf("MapPCIeHopsToDistance(%d, %q, %q) = %v, want %v", tc.hops, tc.numaA, tc.numaB, got, tc.want)
			}
		})
	}
}
