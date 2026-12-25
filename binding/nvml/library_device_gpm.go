package nvml

/*
#cgo CFLAGS: -DNVML_NO_UNVERSIONED_FUNC_DEFS=1 -w
#include "nvml.h"
*/
import "C"

import (
	"sync"
	"time"
)

// GpmSample wraps an allocated NVML GPM sample buffer handle.
type GpmSample struct {
	handle nvmlGpmSample
}

// IsZero reports whether the sample carries no allocated handle.
func (s GpmSample) IsZero() bool {
	return s.handle.Handle == nil
}

// GpmSampleAlloc allocates a new GPM sample buffer. Callers must release it with GpmSampleFree.
func (l *NVML) GpmSampleAlloc() (GpmSample, Return) {
	if l.so.Lookup("nvmlGpmSampleAlloc") != nil {
		return GpmSample{}, ERROR_FUNCTION_NOT_FOUND
	}

	var sample nvmlGpmSample
	ret := nvmlGpmSampleAlloc(&sample)
	if !ret.IsSuccess() {
		return GpmSample{}, ret
	}
	return GpmSample{handle: sample}, ret
}

// GpmSampleFree frees a GPM sample buffer allocated with GpmSampleAlloc.
// Freeing a zero sample is a safe no-op returning SUCCESS.
func (l *NVML) GpmSampleFree(sample GpmSample) Return {
	if sample.IsZero() {
		return SUCCESS
	}
	if l.so.Lookup("nvmlGpmSampleFree") != nil {
		return ERROR_FUNCTION_NOT_FOUND
	}

	return nvmlGpmSampleFree(sample.handle)
}

// GpmMetricsGet computes the requested GPM metrics between two captured samples.
func (l *NVML) GpmMetricsGet(sample1, sample2 GpmSample, metricIds ...GpmMetricId) ([]GpmMetric, Return) {
	if l.so.Lookup("nvmlGpmMetricsGet") != nil {
		return nil, ERROR_FUNCTION_NOT_FOUND
	}
	if sample1.IsZero() || sample2.IsZero() {
		return nil, ERROR_INVALID_ARGUMENT
	}
	if len(metricIds) == 0 || len(metricIds) > int(GPM_METRIC_MAX) {
		return nil, ERROR_INVALID_ARGUMENT
	}

	// Heap-allocate the C struct directly so its layout matches nvml.h on every platform
	// regardless of anonymous metricInfo struct numbering in zz_generated.types.go.
	gpmMetrics := new(C.nvmlGpmMetricsGet_t)
	if len(metricIds) > len(gpmMetrics.metrics) {
		return nil, ERROR_INVALID_ARGUMENT
	}
	// GPM uses a plain version number (nvml.h: NVML_GPM_METRICS_GET_VERSION == 1),
	// not the size-encoded STRUCT_VERSION macro used by size-versioned structs.
	gpmMetrics.version = C.uint(GPM_METRICS_GET_VERSION)
	gpmMetrics.numMetrics = C.uint(len(metricIds))
	for i := range metricIds {
		gpmMetrics.metrics[i].metricId = C.uint(metricIds[i])
	}
	gpmMetrics.sample1.handle = sample1.handle.Handle
	gpmMetrics.sample2.handle = sample2.handle.Handle

	ret := Return(C.nvmlGpmMetricsGet(gpmMetrics))
	if !ret.IsSuccess() {
		return nil, ret
	}

	out := make([]GpmMetric, len(metricIds))
	for i := range metricIds {
		m := gpmMetrics.metrics[i]
		out[i] = GpmMetric{
			MetricId:   uint32(m.metricId),
			NvmlReturn: uint32(m.nvmlReturn),
			Value:      float64(m.value),
		}
	}
	return out, ret
}

// GpmQueryDeviceSupport queries whether the device supports GPU performance monitoring (GPM).
func (l Device) GpmQueryDeviceSupport() (GpmSupport, Return) {
	if l.so.Lookup("nvmlGpmQueryDeviceSupport") != nil {
		return GpmSupport{}, ERROR_FUNCTION_NOT_FOUND
	}

	var gpmSupport GpmSupport
	gpmSupport.Version = GPM_SUPPORT_VERSION
	ret := nvmlGpmQueryDeviceSupport(l.handle, &gpmSupport)
	return gpmSupport, ret
}

// GpmSampleGet captures a GPM sample for this physical device into sample.
func (l Device) GpmSampleGet(sample GpmSample) Return {
	if l.so.Lookup("nvmlGpmSampleGet") != nil {
		return ERROR_FUNCTION_NOT_FOUND
	}
	if sample.IsZero() {
		return ERROR_INVALID_ARGUMENT
	}

	return nvmlGpmSampleGet(l.handle, sample.handle)
}

// GpmMigSampleGet captures a GPM sample for the given MIG GPU instance on this parent physical device.
func (l Device) GpmMigSampleGet(gpuInstanceId uint32, sample GpmSample) Return {
	if l.so.Lookup("nvmlGpmMigSampleGet") != nil {
		return ERROR_FUNCTION_NOT_FOUND
	}
	if sample.IsZero() {
		return ERROR_INVALID_ARGUMENT
	}

	return nvmlGpmMigSampleGet(l.handle, gpuInstanceId, sample.handle)
}

// GpmQueryDeviceSupportV retrieves the support information for GPU performance metrics (GPM) on the device,
// returning a handler that can be used to access different versions of the GPM support information.
func (l Device) GpmQueryDeviceSupportV() GpmSupportHandler {
	return GpmSupportHandler(l)
}

type GpmSupportHandler Device

func (l GpmSupportHandler) V1() (GpmSupport, Return) {
	return Device(l).GpmQueryDeviceSupport()
}

// GpmMetricsGetV retrieves the performance metrics of the device for GPU performance monitoring (GPM),
// returning a handler that can be used to access different versions of the GPM metrics information.
func (l Device) GpmMetricsGetV() GpmMetricsGetHandler {
	return GpmMetricsGetHandler(l)
}

type GpmMetricsGetHandler Device

var gpmLock sync.Mutex

func (l GpmMetricsGetHandler) V1(duration time.Duration, metricIds ...GpmMetricId) ([]GpmMetric, Return) {
	if l.so.Lookup("nvmlGpmMetricsGet") != nil ||
		l.so.Lookup("nvmlGpmSampleAlloc") != nil ||
		l.so.Lookup("nvmlGpmSampleFree") != nil ||
		l.so.Lookup("nvmlGpmSampleGet") != nil {
		return nil, ERROR_FUNCTION_NOT_FOUND
	}
	if len(metricIds) == 0 || len(metricIds) > int(GPM_METRIC_MAX) {
		return nil, ERROR_INVALID_ARGUMENT
	}

	lib := &NVML{so: l.so}
	dev := Device(l)

	gpmSample1, ret := lib.GpmSampleAlloc()
	if !ret.IsSuccess() {
		return nil, ret
	}
	defer func() {
		_ = lib.GpmSampleFree(gpmSample1)
	}()

	gpmSample2, ret := lib.GpmSampleAlloc()
	if !ret.IsSuccess() {
		return nil, ret
	}
	defer func() {
		_ = lib.GpmSampleFree(gpmSample2)
	}()

	ret = func() Return {
		gpmLock.Lock()
		defer gpmLock.Unlock()

		ret = dev.GpmSampleGet(gpmSample1)
		if ret.IsSuccess() {
			time.Sleep(duration)
			ret = dev.GpmSampleGet(gpmSample2)
		}
		return ret
	}()
	if !ret.IsSuccess() {
		return nil, ret
	}

	return lib.GpmMetricsGet(gpmSample1, gpmSample2, metricIds...)
}
