//go:build linux && cgo

package detector

import (
	"k8s.io/apimachinery/pkg/util/sets"

	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/devicemanager/detector/amd"
	"gpustack.ai/gpustack/pkg/devicemanager/detector/ascend"
	"gpustack.ai/gpustack/pkg/devicemanager/detector/biren"
	"gpustack.ai/gpustack/pkg/devicemanager/detector/cambricon"
	"gpustack.ai/gpustack/pkg/devicemanager/detector/denglin"
	"gpustack.ai/gpustack/pkg/devicemanager/detector/enflame"
	"gpustack.ai/gpustack/pkg/devicemanager/detector/hygon"
	"gpustack.ai/gpustack/pkg/devicemanager/detector/iluvatar"
	"gpustack.ai/gpustack/pkg/devicemanager/detector/intel"
	"gpustack.ai/gpustack/pkg/devicemanager/detector/kunlunxin"
	"gpustack.ai/gpustack/pkg/devicemanager/detector/metax"
	"gpustack.ai/gpustack/pkg/devicemanager/detector/mthreads"
	"gpustack.ai/gpustack/pkg/devicemanager/detector/nvidia"
	"gpustack.ai/gpustack/pkg/devicemanager/detector/thead"
)

var supportedDetectorCreators = []struct {
	m string
	c func(device.DetectorOptions) device.Detector
}{
	{amd.Manufacturer, amd.New},
	{ascend.Manufacturer, ascend.New},
	{biren.Manufacturer, biren.New},
	{cambricon.Manufacturer, cambricon.New},
	{denglin.Manufacturer, denglin.New},
	{enflame.Manufacturer, enflame.New},
	{hygon.Manufacturer, hygon.New},
	{iluvatar.Manufacturer, iluvatar.New},
	{intel.Manufacturer, intel.New},
	{kunlunxin.Manufacturer, kunlunxin.New},
	{metax.Manufacturer, metax.New},
	{mthreads.Manufacturer, mthreads.New},
	{nvidia.Manufacturer, nvidia.New},
	{thead.Manufacturer, thead.New},
}

func getAllowedManufacturers(request sets.Set[string]) (allowed sets.Set[string]) {
	original := sets.New[string]()
	for i := range supportedDetectorCreators {
		original.Insert(supportedDetectorCreators[i].m)
	}
	return original.Intersection(request)
}

func getAllowedDetectorCreators(allowed sets.Set[string]) (creators []func(device.DetectorOptions) device.Detector) {
	creators = make([]func(device.DetectorOptions) device.Detector, 0, len(supportedDetectorCreators))
	for i := range supportedDetectorCreators {
		if allowed.Has(supportedDetectorCreators[i].m) {
			creators = append(creators, supportedDetectorCreators[i].c)
		}
	}
	return creators
}
