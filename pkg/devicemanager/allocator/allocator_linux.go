//go:build linux && cgo

package allocator

import (
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/devicemanager/allocator/amd"
	"gpustack.ai/gpustack/pkg/devicemanager/allocator/ascend"
	"gpustack.ai/gpustack/pkg/devicemanager/allocator/biren"
	"gpustack.ai/gpustack/pkg/devicemanager/allocator/cambricon"
	"gpustack.ai/gpustack/pkg/devicemanager/allocator/denglin"
	"gpustack.ai/gpustack/pkg/devicemanager/allocator/enflame"
	"gpustack.ai/gpustack/pkg/devicemanager/allocator/hygon"
	"gpustack.ai/gpustack/pkg/devicemanager/allocator/iluvatar"
	"gpustack.ai/gpustack/pkg/devicemanager/allocator/intel"
	"gpustack.ai/gpustack/pkg/devicemanager/allocator/kunlunxin"
	"gpustack.ai/gpustack/pkg/devicemanager/allocator/metax"
	"gpustack.ai/gpustack/pkg/devicemanager/allocator/mthreads"
	"gpustack.ai/gpustack/pkg/devicemanager/allocator/nvidia"
	"gpustack.ai/gpustack/pkg/devicemanager/allocator/rdma"
	"gpustack.ai/gpustack/pkg/devicemanager/allocator/thead"
)

var rdmaAllocatorCreator = rdma.New

var supportedAllocatorCreators = map[string]func(device.AllocatorOptions) device.Allocator{
	amd.Manufacturer:       amd.New,
	ascend.Manufacturer:    ascend.New,
	biren.Manufacturer:     biren.New,
	cambricon.Manufacturer: cambricon.New,
	denglin.Manufacturer:   denglin.New,
	enflame.Manufacturer:   enflame.New,
	hygon.Manufacturer:     hygon.New,
	iluvatar.Manufacturer:  iluvatar.New,
	intel.Manufacturer:     intel.New,
	kunlunxin.Manufacturer: kunlunxin.New,
	metax.Manufacturer:     metax.New,
	mthreads.Manufacturer:  mthreads.New,
	nvidia.Manufacturer:    nvidia.New,
	thead.Manufacturer:     thead.New,
}
