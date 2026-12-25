// SPDX-FileCopyrightText: 2026 GPUStack, Inc.
// SPDX-License-Identifier: Apache-2.0

package mock

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/devicemanager/mockspec"
	"gpustack.ai/gpustack/pkg/nodefeature"
)

func TestDetectAcceleratorTopology(t *testing.T) {
	specYAML := `
default:
  manufacturers:
    nvidia:
      preset: nvidia-h100
      count: 6
    metax:
      preset: metax-c500
      count: 8
    cambricon:
      preset: cambricon-mlu590
      count: 8
nodes:
  node-mig:
    manufacturers:
      nvidia:
        preset: nvidia-h100-mig
        count: 4
  node-custom:
    manufacturers:
      ascend:
        groups:
          - name: Ascend-950
            memory: 65536
            accelerators:
              - id: NPU-0
                index: 0
                topology:
                  pciBusId: "0000:01:00.0"
                  pciRootId: "0000:00:01.0"
                  pciSwitches: ["0000:00:01.0"]
                  numaAffinity: "0"
                  cpuAffinity: "0-15"
                  fabric:
                    kind: ub
                    id: "ub-domain-1"
              - id: NPU-1
                index: 1
                topology:
                  pciBusId: "0000:02:00.0"
                  pciRootId: "0000:00:01.0"
                  pciSwitches: ["0000:00:01.0"]
                  numaAffinity: "0"
                  cpuAffinity: "0-15"
                  fabric:
                    kind: ub
                    id: "ub-domain-1"
              - id: NPU-2
                index: 2
                topology:
                  pciBusId: "0000:41:00.0"
                  pciRootId: "pci0000:40"
                  numaAffinity: "0"
              - id: NPU-3
                index: 3
                topology:
                  pciBusId: "0000:42:00.0"
                  pciRootId: "pci0000:40"
                  numaAffinity: "0"
              - id: NPU-4
                index: 4
                topology:
                  pciBusId: "0000:81:00.0"
                  pciRootId: "0000:80:01.0"
                  pciSwitches: ["0000:82:00.0", "0000:81:00.0"]
                  numaAffinity: "1"
              - id: NPU-5
                index: 5
                topology:
                  pciBusId: "0000:83:00.0"
                  pciRootId: "0000:80:01.0"
                  pciSwitches: ["0000:84:00.0", "0000:81:00.0"]
                  numaAffinity: "1"
              - id: NPU-6
                index: 6
              - id: NPU-7
                index: 7
                topology:
                  pciBusId: "0000:62:00.0"
                  pciRootId: "0000:60:01.0"
                  pciSwitches: ["0000:61:00.0"]
                  numaAffinity: "0"
              - id: NPU-8
                index: 8
                topology:
                  pciBusId: "0000:63:00.0"
                  pciRootId: "0000:60:01.0"
                  pciSwitches: ["0000:61:00.0"]
                  numaAffinity: "0"
      nvidia:
        groups:
          - name: H100
            memory: 81920
            accelerators:
              - id: GPU-A
                index: 0
                topology:
                  pciBusId: "0000:01:00.0"
                  pciRootId: "0000:00:01.0"
                  numaAffinity: "0"
                  fabric:
                    kind: nvlink
                    id: "cluster-1"
                    cliqueId: "0"
              - id: GPU-B
                index: 1
                topology:
                  pciBusId: "0000:02:00.0"
                  pciRootId: "0000:00:02.0"
                  numaAffinity: "0"
                  fabric:
                    kind: nvlink
                    id: "cluster-1"
                    cliqueId: "1"
  node-fault:
    manufacturers:
      nvidia:
        preset: nvidia-h100
        count: 2
        fault:
          totalFailure: "boom"
      amd:
        groups:
          - name: MI300X
            memory: 196592
            accelerators:
              - id: AMD-0
                index: 0
                queryState: fatalError
`
	specPath := writeSpecFile(t, t.TempDir(), specYAML)
	store, err := mockspec.NewStore(specPath)
	require.NoError(t, err)

	t.Run("nvlink fabric connects across NUMA deterministically", func(t *testing.T) {
		det := NewDetector(nodefeature.ManufacturerNVIDIA, "worker-0", store)
		raw1, err := det.DetectAcceleratorTopology(false)
		require.NoError(t, err)
		raw2, err := det.DetectAcceleratorTopology(true)
		require.NoError(t, err)

		norm1 := device.NormalizeTopology(raw1)
		norm2 := device.NormalizeTopology(raw2)
		assert.Equal(t, norm1, norm2)
		require.Len(t, norm1.Devices, 6)
		assert.Equal(t, "0000:0e:00.0", norm1.Devices[0].BDF)
		assert.Equal(t, "0-51,104-155", norm1.Devices[0].CPUAffinity)
		assert.Equal(t, "0", norm1.Devices[0].NUMAAffinity)
		// Device 0 (NUMA 0) and device 4 (NUMA 1) share NVLink fabric.
		assert.Equal(t, device.TopologyDistanceLink, norm1.Distances[0][4])
		assert.Equal(t, "NVLink", norm1.Labels[0][4])
	})

	t.Run("pcie and numa presets resolve PXB, NODE, and SYS", func(t *testing.T) {
		det := NewDetector(nodefeature.ManufacturerCambricon, "worker-0", store)
		raw, err := det.DetectAcceleratorTopology(false)
		require.NoError(t, err)
		norm := device.NormalizeTopology(raw)
		require.Len(t, norm.Devices, 8)
		assert.Equal(t, device.TopologyDistancePXB, norm.Distances[0][1])
		assert.Equal(t, device.TopologyDistanceNode, norm.Distances[0][2])
		assert.Equal(t, device.TopologyDistanceSys, norm.Distances[0][4])
		assert.NotEmpty(t, norm.CrossCPUPairs)
	})

	t.Run("mig preset without fabric resolves NODE across distinct root complexes", func(t *testing.T) {
		det := NewDetector(nodefeature.ManufacturerNVIDIA, "node-mig", store)
		raw, err := det.DetectAcceleratorTopology(false)
		require.NoError(t, err)
		norm := device.NormalizeTopology(raw)
		require.Len(t, norm.Devices, 4)
		assert.Equal(t, device.TopologyDistanceNode, norm.Distances[0][1])
	})

	t.Run("custom node exercises UB, PIX, PXB, PHB, NODE, SYS, UNK, and CliqueID split", func(t *testing.T) {
		ascendDet := NewDetector(nodefeature.ManufacturerAscend, "node-custom", store)
		raw, err := ascendDet.DetectAcceleratorTopology(false)
		require.NoError(t, err)
		norm := device.NormalizeTopology(raw)
		require.Len(t, norm.Devices, 9)

		assert.Equal(t, device.TopologyDistanceLink, norm.Distances[0][1])
		assert.Equal(t, "UB", norm.Labels[0][1])
		assert.Equal(t, device.TopologyDistanceNode, norm.Distances[0][2])
		assert.Equal(t, device.TopologyDistancePHB, norm.Distances[2][3])
		assert.Equal(t, device.TopologyDistanceSys, norm.Distances[0][4])
		assert.Equal(t, device.TopologyDistancePXB, norm.Distances[4][5])
		assert.Equal(t, device.TopologyDistanceUnknown, norm.Distances[0][6])
		assert.Equal(t, device.TopologyDistancePIX, norm.Distances[7][8])

		nvDet := NewDetector(nodefeature.ManufacturerNVIDIA, "node-custom", store)
		nvRaw, err := nvDet.DetectAcceleratorTopology(false)
		require.NoError(t, err)
		nvNorm := device.NormalizeTopology(nvRaw)
		// Same fabric ID but distinct CliqueIDs must not be marked LINK.
		assert.Equal(t, device.TopologyDistanceNode, nvNorm.Distances[0][1])
	})

	t.Run("unconfigured manufacturer and fault injection", func(t *testing.T) {
		emptyDet := NewDetector(nodefeature.ManufacturerIntel, "worker-0", store)
		emptyMat, err := emptyDet.DetectAcceleratorTopology(false)
		require.NoError(t, err)
		assert.Empty(t, emptyMat.Devices)

		faultDet := NewDetector(nodefeature.ManufacturerNVIDIA, "node-fault", store)
		_, err = faultDet.DetectAcceleratorTopology(false)
		require.Error(t, err)

		fatalDet := NewDetector(nodefeature.ManufacturerAMD, "node-fault", store)
		_, err = fatalDet.DetectAcceleratorTopology(false)
		require.Error(t, err)
	})
}
