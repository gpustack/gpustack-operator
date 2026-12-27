package v1alpha1

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gpustack.ai/gpustack/pkg/utils/json"
)

// TestInstanceTypeAcceleratorDetailSliceablePredicates pins that the pool's two slicing
// predicates are independent. Logical and physical slicing are mutually exclusive per
// ACCELERATOR — the per-accelerator device.IsLogicallySliceable folds in !IsPartitioned for
// exactly that reason — but a pool aggregates accelerators of both kinds, and a mixed node
// advertises both families at once. Making
// either predicate exclude the other here would starve a mixed pool of logical slices, or let an
// all-partitioned pool read as logically sliceable.
func TestInstanceTypeAcceleratorDetailSliceablePredicates(t *testing.T) {
	cases := []struct {
		name         string
		logical      int32
		physical     int32
		wantLogical  bool
		wantPhysical bool
	}{
		{name: "no slicing at all", wantLogical: false, wantPhysical: false},
		{name: "logical only", logical: 128, wantLogical: true, wantPhysical: false},
		{name: "physical only", physical: 4, wantLogical: false, wantPhysical: true},
		{
			name: "mixed pool advertises both", logical: 128, physical: 4,
			wantLogical: true, wantPhysical: true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			detail := InstanceTypeAcceleratorDetail{
				SlicedDetail: AcceleratorSlicedDetail{
					Logical:  AcceleratorSlicedLogicalDetail{Count: c.logical},
					Physical: AcceleratorSlicedPhysicalDetail{Count: c.physical},
				},
			}
			assert.Equal(t, c.wantLogical, detail.IsLogicallySliceable())
			assert.Equal(t, c.wantPhysical, detail.IsPhysicallySliceable())
		})
	}
}

func TestInstanceTypeAcceleratorDetailAllocatorMode(t *testing.T) {
	cases := []struct {
		name           string
		mode           DeviceAllocatorMode
		wantEffective  DeviceAllocatorMode
		wantIsExternal bool
		wantIsMixed    bool
		wantJSONKey    bool
	}{
		{
			name:           "empty defaults to managed for rolling upgrades",
			mode:           "",
			wantEffective:  DeviceAllocatorModeManaged,
			wantIsExternal: false,
			wantIsMixed:    false,
			wantJSONKey:    false,
		},
		{
			name:           "managed pool",
			mode:           DeviceAllocatorModeManaged,
			wantEffective:  DeviceAllocatorModeManaged,
			wantIsExternal: false,
			wantIsMixed:    false,
			wantJSONKey:    true,
		},
		{
			name:           "external pool",
			mode:           DeviceAllocatorModeExternal,
			wantEffective:  DeviceAllocatorModeExternal,
			wantIsExternal: true,
			wantIsMixed:    false,
			wantJSONKey:    true,
		},
		{
			name:           "mixed pool",
			mode:           DeviceAllocatorModeMixed,
			wantEffective:  DeviceAllocatorModeMixed,
			wantIsExternal: false,
			wantIsMixed:    true,
			wantJSONKey:    true,
		},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			detail := InstanceTypeAcceleratorDetail{
				Memory:        "81920Mi",
				AllocatorMode: c.mode,
			}

			assert.Equal(t, c.wantEffective, detail.EffectiveAllocatorMode())
			assert.Equal(t, c.wantIsExternal, detail.IsExternalAllocator())
			assert.Equal(t, c.wantIsMixed, detail.IsMixedAllocator())

			raw, err := json.Marshal(&detail)
			require.NoError(t, err)
			if c.wantJSONKey {
				assert.Contains(t, string(raw), `"allocatorMode":"`+string(c.mode)+`"`)
			} else {
				assert.NotContains(t, string(raw), `"allocatorMode"`)
			}

			var fromJSON InstanceTypeAcceleratorDetail
			require.NoError(t, json.Unmarshal(raw, &fromJSON))
			assert.Equal(t, c.mode, fromJSON.AllocatorMode)
			assert.Equal(t, c.wantEffective, fromJSON.EffectiveAllocatorMode())

			inst := &InstanceType{
				Status: InstanceTypeStatus{
					Detail: InstanceTypeDetail{
						Manufacturer:                  "nvidia",
						InstanceTypeAcceleratorDetail: detail,
					},
				},
			}
			copied := inst.DeepCopy()
			assert.Equal(t, c.mode, copied.Status.Detail.AllocatorMode)

			protoRaw, err := inst.Marshal()
			require.NoError(t, err)
			fromProto := &InstanceType{}
			require.NoError(t, fromProto.Unmarshal(protoRaw))
			assert.Equal(t, c.mode, fromProto.Status.Detail.AllocatorMode)
		})
	}

	crds := GetCustomResourceDefinitions()
	for _, kind := range []string{"InstanceType", "AcceleratorType"} {
		t.Run(kind+" schema", func(t *testing.T) {
			crd := crds[kind]
			require.NotNil(t, crd, "%s CRD is not registered", kind)
			require.Len(t, crd.Spec.Versions, 1)
			detailSchema := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["status"].Properties["detail"]
			assert.Contains(t, detailSchema.Properties, "allocatorMode")
			assert.NotContains(t, detailSchema.Required, "allocatorMode")
			modeSchema := detailSchema.Properties["allocatorMode"]
			values := make([]string, 0, len(modeSchema.Enum))
			for _, value := range modeSchema.Enum {
				values = append(values, string(value.Raw))
			}
			assert.ElementsMatch(t, []string{`"Managed"`, `"External"`, `"Mixed"`}, values)
		})
	}
}
