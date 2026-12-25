package hgml

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gpustack.ai/gpustack/binding"
)

func TestGpmPrimitives_SymbolLookupAndValidation(t *testing.T) {
	allGpmSymbols := func(omit string) *fakeHGMLLibrary {
		syms := map[string]error{
			"hgmlGpmQueryDeviceSupport": nil,
			"hgmlGpmSampleAlloc":        nil,
			"hgmlGpmSampleFree":         nil,
			"hgmlGpmSampleGet":          nil,
			"hgmlGpmMigSampleGet":       nil,
			"hgmlGpmMetricsGet":         nil,
		}
		delete(syms, omit)
		return &fakeHGMLLibrary{symbols: syms}
	}

	var sentinel byte
	nonZeroSample := GpmSample{
		handle: hgmlGpmSample{
			Handle: (*_Ctype_struct_hgmlGpmSample_st)(unsafe.Pointer(&sentinel)),
		},
	}

	t.Run("missing symbols return ERROR_FUNCTION_NOT_FOUND", func(t *testing.T) {
		cases := []struct {
			name string
			omit string
			call func(lib *HGML, dev Device) Return
		}{
			{
				name: "Device.GpmQueryDeviceSupport",
				omit: "hgmlGpmQueryDeviceSupport",
				call: func(_ *HGML, dev Device) Return {
					_, ret := dev.GpmQueryDeviceSupport()
					return ret
				},
			},
			{
				name: "Device.GpmQueryDeviceSupportV().V1",
				omit: "hgmlGpmQueryDeviceSupport",
				call: func(_ *HGML, dev Device) Return {
					_, ret := dev.GpmQueryDeviceSupportV().V1()
					return ret
				},
			},
			{
				name: "HGML.GpmSampleAlloc",
				omit: "hgmlGpmSampleAlloc",
				call: func(lib *HGML, _ Device) Return {
					_, ret := lib.GpmSampleAlloc()
					return ret
				},
			},
			{
				name: "HGML.GpmSampleFree on non-zero sample",
				omit: "hgmlGpmSampleFree",
				call: func(lib *HGML, _ Device) Return {
					return lib.GpmSampleFree(nonZeroSample)
				},
			},
			{
				name: "Device.GpmSampleGet",
				omit: "hgmlGpmSampleGet",
				call: func(_ *HGML, dev Device) Return {
					return dev.GpmSampleGet(nonZeroSample)
				},
			},
			{
				name: "Device.GpmMigSampleGet",
				omit: "hgmlGpmMigSampleGet",
				call: func(_ *HGML, dev Device) Return {
					return dev.GpmMigSampleGet(5, nonZeroSample)
				},
			},
			{
				name: "HGML.GpmMetricsGet",
				omit: "hgmlGpmMetricsGet",
				call: func(lib *HGML, _ Device) Return {
					_, ret := lib.GpmMetricsGet(nonZeroSample, nonZeroSample, GPM_METRIC_SM_UTIL)
					return ret
				},
			},
			{
				name: "Device.GpmMetricsGetV().V1 missing hgmlGpmMetricsGet",
				omit: "hgmlGpmMetricsGet",
				call: func(_ *HGML, dev Device) Return {
					_, ret := dev.GpmMetricsGetV().V1(0, GPM_METRIC_SM_UTIL)
					return ret
				},
			},
			{
				name: "Device.GpmMetricsGetV().V1 missing hgmlGpmSampleAlloc",
				omit: "hgmlGpmSampleAlloc",
				call: func(_ *HGML, dev Device) Return {
					_, ret := dev.GpmMetricsGetV().V1(0, GPM_METRIC_SM_UTIL)
					return ret
				},
			},
			{
				name: "Device.GpmMetricsGetV().V1 missing hgmlGpmSampleFree",
				omit: "hgmlGpmSampleFree",
				call: func(_ *HGML, dev Device) Return {
					_, ret := dev.GpmMetricsGetV().V1(0, GPM_METRIC_SM_UTIL)
					return ret
				},
			},
			{
				name: "Device.GpmMetricsGetV().V1 missing hgmlGpmSampleGet",
				omit: "hgmlGpmSampleGet",
				call: func(_ *HGML, dev Device) Return {
					_, ret := dev.GpmMetricsGetV().V1(0, GPM_METRIC_SM_UTIL)
					return ret
				},
			},
		}

		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				so := allGpmSymbols(c.omit)
				lib := &HGML{so: so}
				dev := Device{so: so}
				assert.Equal(t, ERROR_FUNCTION_NOT_FOUND, c.call(lib, dev))
			})
		}
	})

	t.Run("GpmSampleFree on zero sample is a safe no-op returning SUCCESS", func(t *testing.T) {
		var zero GpmSample
		assert.True(t, zero.IsZero())
		assert.False(t, nonZeroSample.IsZero())

		lib := &HGML{so: &fakeHGMLLibrary{symbols: map[string]error{}}}
		assert.Equal(t, SUCCESS, lib.GpmSampleFree(zero))
	})

	t.Run("zero sample rejected before CGO", func(t *testing.T) {
		so := allGpmSymbols("")
		lib := &HGML{so: so}
		dev := Device{so: so}

		cases := []struct {
			name string
			call func() Return
		}{
			{
				name: "Device.GpmSampleGet with zero sample",
				call: func() Return { return dev.GpmSampleGet(GpmSample{}) },
			},
			{
				name: "Device.GpmMigSampleGet with zero sample",
				call: func() Return { return dev.GpmMigSampleGet(1, GpmSample{}) },
			},
			{
				name: "HGML.GpmMetricsGet with zero sample1",
				call: func() Return {
					metrics, ret := lib.GpmMetricsGet(GpmSample{}, nonZeroSample, GPM_METRIC_SM_UTIL)
					assert.Nil(t, metrics)
					return ret
				},
			},
			{
				name: "HGML.GpmMetricsGet with zero sample2",
				call: func() Return {
					metrics, ret := lib.GpmMetricsGet(nonZeroSample, GpmSample{}, GPM_METRIC_SM_UTIL)
					assert.Nil(t, metrics)
					return ret
				},
			},
		}

		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				assert.Equal(t, ERROR_INVALID_ARGUMENT, c.call())
			})
		}
	})

	t.Run("GpmMetricsGet validates metricIds bounds", func(t *testing.T) {
		tooMany := make([]GpmMetricId, int(GPM_METRIC_MAX)+1)
		for i := range tooMany {
			tooMany[i] = GPM_METRIC_SM_UTIL
		}

		cases := []struct {
			name      string
			metricIds []GpmMetricId
		}{
			{
				name:      "empty metricIds",
				metricIds: nil,
			},
			{
				name:      "exceeds GPM_METRIC_MAX",
				metricIds: tooMany,
			},
		}

		so := allGpmSymbols("")
		lib := &HGML{so: so}
		dev := Device{so: so}
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				metrics, ret := lib.GpmMetricsGet(nonZeroSample, nonZeroSample, c.metricIds...)
				assert.Nil(t, metrics)
				assert.Equal(t, ERROR_INVALID_ARGUMENT, ret)

				metrics, ret = dev.GpmMetricsGetV().V1(0, c.metricIds...)
				assert.Nil(t, metrics)
				assert.Equal(t, ERROR_INVALID_ARGUMENT, ret)
			})
		}
	})
}

func TestGpmPrimitives_SharedLibraryABI(t *testing.T) {
	if soPath := os.Getenv("GPUSTACK_TEST_HGML_GPM_SO"); soPath != "" {
		so := binding.NewLibrary([]string{soPath})
		require.NoError(t, so.Load())

		lib := &HGML{so: so}
		dev, ret := lib.DeviceGetHandleByIndex(0)
		require.Equal(t, SUCCESS, ret)

		support, ret := dev.GpmQueryDeviceSupport()
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, uint32(2), uint32(GPM_SUPPORT_VERSION))
		assert.Equal(t, uint32(GPM_SUPPORT_VERSION), support.Version)
		assert.Equal(t, uint32(1), support.IsSupportedDevice)

		supportV1, ret := dev.GpmQueryDeviceSupportV().V1()
		require.Equal(t, SUCCESS, ret)
		assert.Equal(t, support, supportV1)

		s1, ret := lib.GpmSampleAlloc()
		require.Equal(t, SUCCESS, ret)
		require.False(t, s1.IsZero())

		s2, ret := lib.GpmSampleAlloc()
		require.Equal(t, SUCCESS, ret)
		require.False(t, s2.IsZero())

		require.Equal(t, SUCCESS, dev.GpmSampleGet(s1))
		require.Equal(t, SUCCESS, dev.GpmMigSampleGet(9, s2))

		metrics, ret := lib.GpmMetricsGet(s1, s2, GPM_METRIC_SM_UTIL, GPM_METRIC_DRAM_BW_UTIL)
		require.Equal(t, SUCCESS, ret)
		require.Len(t, metrics, 2)
		assert.Equal(t, 2, cap(metrics), "returned slice must be copied out and not backed by fixed array")
		assert.Equal(t, uint32(GPM_METRIC_SM_UTIL), metrics[0].MetricId)
		assert.Equal(t, uint32(SUCCESS), metrics[0].HgmlReturn)
		assert.InDelta(t, 63.25, metrics[0].Value, 1e-9)
		assert.Equal(t, uint32(GPM_METRIC_DRAM_BW_UTIL), metrics[1].MetricId)
		assert.Equal(t, uint32(ERROR_NOT_SUPPORTED), metrics[1].HgmlReturn)

		maxIDs := make([]GpmMetricId, int(GPM_METRIC_MAX))
		for i := range maxIDs {
			maxIDs[i] = GPM_METRIC_SM_UTIL
		}
		maxMetrics, ret := lib.GpmMetricsGet(s1, s2, maxIDs...)
		require.Equal(t, SUCCESS, ret)
		require.Len(t, maxMetrics, int(GPM_METRIC_MAX))
		assert.Equal(t, int(GPM_METRIC_MAX), cap(maxMetrics))
		assert.InDelta(t, 63.25, maxMetrics[len(maxMetrics)-1].Value, 1e-9)

		errMetrics, ret := lib.GpmMetricsGet(s1, s2, GPM_METRIC_MAX-1)
		assert.Nil(t, errMetrics)
		assert.Equal(t, ERROR_NO_DATA, ret)

		require.Equal(t, SUCCESS, lib.GpmSampleFree(s1))
		require.Equal(t, SUCCESS, lib.GpmSampleFree(s2))
		require.Equal(t, SUCCESS, lib.GpmSampleFree(GpmSample{}))

		compatMetrics, ret := dev.GpmMetricsGetV().V1(time.Millisecond, GPM_METRIC_SM_UTIL)
		require.Equal(t, SUCCESS, ret)
		require.Len(t, compatMetrics, 1)
		assert.Equal(t, 1, cap(compatMetrics))
		assert.InDelta(t, 63.25, compatMetrics[0].Value, 1e-9)

		t.Setenv("GPUSTACK_TEST_HGML_ALLOC_FAIL", "1")
		failedSample, ret := lib.GpmSampleAlloc()
		assert.True(t, failedSample.IsZero())
		assert.Equal(t, ERROR_MEMORY, ret)
		return
	}

	dir := t.TempDir()
	srcPath := filepath.Join(dir, "fixture_gpm.c")
	soPath := filepath.Join(dir, "libhgml_gpm_test.so")
	logPath := filepath.Join(dir, "gpm.log")

	src := fmt.Sprintf(`
#include <stdint.h>
#include <stdio.h>
#include <stdlib.h>

typedef struct {
	void *handle;
} hgmlGpmSample_t;

typedef struct {
	unsigned int metricId;
	unsigned int hgmlReturn;
	double value;
	struct {
		char *shortName;
		char *longName;
		char *unit;
	} metricInfo;
} hgmlGpmMetric_t;

typedef struct {
	unsigned int version;
	unsigned int numMetrics;
	hgmlGpmSample_t sample1;
	hgmlGpmSample_t sample2;
	hgmlGpmMetric_t metrics[%d];
} hgmlGpmMetricsGet_t;

typedef struct {
	unsigned int version;
	unsigned int isSupportedDevice;
} hgmlGpmSupport_t;

static unsigned long next_sample = 200;

static void record_line(const char *line) {
	const char *path = getenv("GPUSTACK_TEST_HGML_GPM_LOG");
	if (!path) return;
	FILE *f = fopen(path, "a");
	if (!f) return;
	fprintf(f, "%%s\n", line);
	fclose(f);
}

int hgmlDeviceGetHandleByIndex_v2(unsigned int index, void **device) {
	if (!device || index != 0) return %d;
	*device = (void *)(uintptr_t)0xBEEF;
	return 0;
}

int hgmlGpmQueryDeviceSupport(void *device, hgmlGpmSupport_t *gpmSupport) {
	char buf[128];
	snprintf(buf, sizeof(buf), "support:dev=0x%%lx:ver=%%u",
		(unsigned long)(uintptr_t)device, gpmSupport ? gpmSupport->version : 0u);
	record_line(buf);
	if (!gpmSupport || gpmSupport->version != %d) {
		return %d;
	}
	gpmSupport->isSupportedDevice = 1;
	return 0;
}

int hgmlGpmSampleAlloc(hgmlGpmSample_t *sample) {
	if (!sample) return %d;
	if (getenv("GPUSTACK_TEST_HGML_ALLOC_FAIL") != NULL) {
		sample->handle = (void *)(uintptr_t)0xdead;
		return %d;
	}
	sample->handle = (void *)(uintptr_t)(++next_sample);
	return 0;
}

int hgmlGpmSampleFree(hgmlGpmSample_t sample) {
	char buf[128];
	snprintf(buf, sizeof(buf), "free:sample=%%lu", (unsigned long)(uintptr_t)sample.handle);
	record_line(buf);
	return 0;
}

int hgmlGpmSampleGet(void *device, hgmlGpmSample_t sample) {
	char buf[128];
	snprintf(buf, sizeof(buf), "sample:dev=0x%%lx:sample=%%lu",
		(unsigned long)(uintptr_t)device, (unsigned long)(uintptr_t)sample.handle);
	record_line(buf);
	return 0;
}

int hgmlGpmMigSampleGet(void *device, unsigned int gpuInstanceId, hgmlGpmSample_t sample) {
	char buf[128];
	snprintf(buf, sizeof(buf), "mig_sample:dev=0x%%lx:gi=%%u:sample=%%lu",
		(unsigned long)(uintptr_t)device, gpuInstanceId, (unsigned long)(uintptr_t)sample.handle);
	record_line(buf);
	return 0;
}

int hgmlGpmMetricsGet(hgmlGpmMetricsGet_t *metricsGet) {
	char buf[192];
	snprintf(buf, sizeof(buf), "metrics:ver=%%u:num=%%u:s1=%%lu:s2=%%lu",
		metricsGet ? metricsGet->version : 0u,
		metricsGet ? metricsGet->numMetrics : 0u,
		metricsGet ? (unsigned long)(uintptr_t)metricsGet->sample1.handle : 0ul,
		metricsGet ? (unsigned long)(uintptr_t)metricsGet->sample2.handle : 0ul);
	record_line(buf);
	if (!metricsGet || metricsGet->version != %d) {
		return %d;
	}
	if (metricsGet->numMetrics > 0 && metricsGet->metrics[0].metricId == %d) {
		return %d;
	}
	for (unsigned int i = 0; i < metricsGet->numMetrics; i++) {
		if (metricsGet->metrics[i].metricId == %d) {
			metricsGet->metrics[i].hgmlReturn = 0;
			metricsGet->metrics[i].value = 63.25;
		} else {
			metricsGet->metrics[i].hgmlReturn = %d;
			metricsGet->metrics[i].value = 0.0;
		}
	}
	return 0;
}
`,
		int(GPM_METRIC_MAX),
		int(ERROR_INVALID_ARGUMENT),
		int(GPM_SUPPORT_VERSION),
		int(ERROR_ARGUMENT_VERSION_MISMATCH),
		int(ERROR_INVALID_ARGUMENT),
		int(ERROR_MEMORY),
		int(GPM_METRICS_GET_VERSION),
		int(ERROR_ARGUMENT_VERSION_MISMATCH),
		int(GPM_METRIC_MAX-1),
		int(ERROR_NO_DATA),
		int(GPM_METRIC_SM_UTIL),
		int(ERROR_NOT_SUPPORTED),
	)

	require.NoError(t, os.WriteFile(srcPath, []byte(src), 0o600))
	args := []string{}
	if runtime.GOOS == "darwin" {
		args = append(args, "-dynamiclib")
	} else {
		args = append(args, "-shared", "-fPIC")
	}
	args = append(args, srcPath, "-o", soPath)
	out, err := exec.Command("cc", args...).CombinedOutput()
	require.NoError(t, err, "%s", out)

	cmd := exec.Command(os.Args[0], "-test.run=^TestGpmPrimitives_SharedLibraryABI$")
	cmd.Env = append(os.Environ(),
		"GPUSTACK_TEST_HGML_GPM_SO="+soPath,
		"GPUSTACK_TEST_HGML_GPM_LOG="+logPath,
	)
	out, err = cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)

	got, err := os.ReadFile(logPath)
	require.NoError(t, err)
	expected := fmt.Sprintf(
		"support:dev=0xbeef:ver=2\n"+
			"support:dev=0xbeef:ver=2\n"+
			"sample:dev=0xbeef:sample=201\n"+
			"mig_sample:dev=0xbeef:gi=9:sample=202\n"+
			"metrics:ver=1:num=2:s1=201:s2=202\n"+
			"metrics:ver=1:num=%d:s1=201:s2=202\n"+
			"metrics:ver=1:num=1:s1=201:s2=202\n"+
			"free:sample=201\n"+
			"free:sample=202\n"+
			"sample:dev=0xbeef:sample=203\n"+
			"sample:dev=0xbeef:sample=204\n"+
			"metrics:ver=1:num=1:s1=203:s2=204\n"+
			"free:sample=204\n"+
			"free:sample=203\n",
		int(GPM_METRIC_MAX),
	)
	assert.Equal(t, expected, string(got))
}
