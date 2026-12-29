package nodefeature

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	"k8s.io/apimachinery/pkg/util/validation"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
)

func TestAcceleratableResourceNames(t *testing.T) {
	// The sliced mode advertises two distinct keys: the bare card-count /
	// injection-token key `.sliced` (via device-plugin, returned by
	// GetAcceleratableResourceName) and the fine-grained counting key
	// `.sliced.units` (via Patch Node). They must not collide.
	assert.Equal(t, core.ResourceName("nvidia.com/gpu"),
		GetAcceleratableResourceName(ManufacturerNVIDIA, workercore.DeviceAllocationModeExclusive))
	assert.Equal(t, core.ResourceName("nvidia.com/gpu.shared"),
		GetAcceleratableResourceName(ManufacturerNVIDIA, workercore.DeviceAllocationModeShared))
	assert.Equal(t, core.ResourceName("nvidia.com/gpu.sliced"),
		GetAcceleratableResourceName(ManufacturerNVIDIA, workercore.DeviceAllocationModeSliced))
	assert.Equal(t, core.ResourceName("nvidia.com/gpu.sliced.units"),
		GetAcceleratableSlicedUnitsResourceName(ManufacturerNVIDIA))

	// The three gate-2 node-level sliced budget keys are distinct fine-grained
	// suffixes layered under ".sliced"; they must not collide with ".sliced.units"
	// or with each other.
	assert.Equal(t, core.ResourceName("nvidia.com/gpu.sliced.cores-percentage"),
		GetAcceleratableSlicedCoresPercentageResourceName(ManufacturerNVIDIA))
	assert.Equal(t, core.ResourceName("nvidia.com/gpu.sliced.memory-percentage"),
		GetAcceleratableSlicedMemoryPercentageResourceName(ManufacturerNVIDIA))
	assert.Equal(t, core.ResourceName("nvidia.com/gpu.sliced.memory-mib"),
		GetAcceleratableSlicedMemoryMibResourceName(ManufacturerNVIDIA))

	// The SSH sidecar's device-only visibility resource lives under a distinct domain,
	// outside the accelerator families, so admission does not read it as a mode.
	assert.Equal(t, core.ResourceName("device.gpustack.ai/nvidia.visibility"),
		GetAcceleratableResourceName(ManufacturerNVIDIA, workercore.DeviceAllocationModeVisibility))

	// Intel registers whole-card and shared resource keys with no runtimeName or partitionKind.
	assert.Equal(t, core.ResourceName("intel.com/gpu"),
		GetAcceleratableResourceName(ManufacturerIntel, workercore.DeviceAllocationModeExclusive))
	assert.Equal(t, core.ResourceName("intel.com/gpu.shared"),
		GetAcceleratableResourceName(ManufacturerIntel, workercore.DeviceAllocationModeShared))
	assert.Equal(t, core.ResourceName("device.gpustack.ai/intel.visibility"),
		GetAcceleratableResourceName(ManufacturerIntel, workercore.DeviceAllocationModeVisibility))
	assert.Empty(t, GetAcceleratableRuntimeName(ManufacturerIntel))
	assert.Empty(t, GetPartitionKind(ManufacturerIntel))
	assert.Empty(t, GetAcceleratableResourceName(ManufacturerIntel, workercore.DeviceAllocationModePartitioned))
	assert.Empty(t, GetAcceleratablePartitionedUnitsResourceName(ManufacturerIntel))

	// Denglin registers whole-card and shared resource keys under runtimeName dlrt with no partitionKind.
	assert.Equal(t, core.ResourceName("denglinai.com/gpu"),
		GetAcceleratableResourceName(ManufacturerDenglin, workercore.DeviceAllocationModeExclusive))
	assert.Equal(t, core.ResourceName("denglinai.com/gpu.shared"),
		GetAcceleratableResourceName(ManufacturerDenglin, workercore.DeviceAllocationModeShared))
	assert.Equal(t, core.ResourceName("device.gpustack.ai/denglin.visibility"),
		GetAcceleratableResourceName(ManufacturerDenglin, workercore.DeviceAllocationModeVisibility))
	assert.Equal(t, "dlrt", GetAcceleratableRuntimeName(ManufacturerDenglin))
	assert.Empty(t, GetPartitionKind(ManufacturerDenglin))
	assert.Empty(t, GetAcceleratableResourceName(ManufacturerDenglin, workercore.DeviceAllocationModePartitioned))
	assert.Empty(t, GetAcceleratablePartitionedUnitsResourceName(ManufacturerDenglin))

	// Biren registers whole-card and shared resource keys with no runtimeName or partitionKind.
	assert.Equal(t, core.ResourceName("birentech.com/gpu"),
		GetAcceleratableResourceName(ManufacturerBiren, workercore.DeviceAllocationModeExclusive))
	assert.Equal(t, core.ResourceName("birentech.com/gpu.shared"),
		GetAcceleratableResourceName(ManufacturerBiren, workercore.DeviceAllocationModeShared))
	assert.Equal(t, core.ResourceName("device.gpustack.ai/biren.visibility"),
		GetAcceleratableResourceName(ManufacturerBiren, workercore.DeviceAllocationModeVisibility))
	assert.Empty(t, GetAcceleratableRuntimeName(ManufacturerBiren))
	assert.Empty(t, GetPartitionKind(ManufacturerBiren))
	assert.Empty(t, GetAcceleratableResourceName(ManufacturerBiren, workercore.DeviceAllocationModePartitioned))
	assert.Empty(t, GetAcceleratablePartitionedUnitsResourceName(ManufacturerBiren))

	// Enflame registers whole-card and shared resource keys under runtimeName enflame with no partitionKind.
	assert.Equal(t, core.ResourceName("enflame.com/gcu"),
		GetAcceleratableResourceName(ManufacturerEnflame, workercore.DeviceAllocationModeExclusive))
	assert.Equal(t, core.ResourceName("enflame.com/gcu.shared"),
		GetAcceleratableResourceName(ManufacturerEnflame, workercore.DeviceAllocationModeShared))
	assert.Equal(t, core.ResourceName("device.gpustack.ai/enflame.visibility"),
		GetAcceleratableResourceName(ManufacturerEnflame, workercore.DeviceAllocationModeVisibility))
	assert.Equal(t, "enflame", GetAcceleratableRuntimeName(ManufacturerEnflame))
	assert.Empty(t, GetPartitionKind(ManufacturerEnflame))
	assert.Empty(t, GetAcceleratableResourceName(ManufacturerEnflame, workercore.DeviceAllocationModePartitioned))
	assert.Empty(t, GetAcceleratablePartitionedUnitsResourceName(ManufacturerEnflame))

	// Kunlunxin registers whole-card and shared resource keys with no runtimeName or partitionKind.
	assert.Equal(t, core.ResourceName("kunlunxin.com/xpu"),
		GetAcceleratableResourceName(ManufacturerKunlunxin, workercore.DeviceAllocationModeExclusive))
	assert.Equal(t, core.ResourceName("kunlunxin.com/xpu.shared"),
		GetAcceleratableResourceName(ManufacturerKunlunxin, workercore.DeviceAllocationModeShared))
	assert.Equal(t, core.ResourceName("device.gpustack.ai/kunlunxin.visibility"),
		GetAcceleratableResourceName(ManufacturerKunlunxin, workercore.DeviceAllocationModeVisibility))
	assert.Empty(t, GetAcceleratableRuntimeName(ManufacturerKunlunxin))
	assert.Empty(t, GetPartitionKind(ManufacturerKunlunxin))
	assert.Empty(t, GetAcceleratableResourceName(ManufacturerKunlunxin, workercore.DeviceAllocationModePartitioned))
	assert.Empty(t, GetAcceleratablePartitionedUnitsResourceName(ManufacturerKunlunxin))
}

func TestGetPciClassPrefixes(t *testing.T) {
	defaultPrefixes := []string{"02", "03", "0b", "12"}
	assert.Equal(t, defaultPrefixes, GetAcceleratablePciClassPrefixes())
	assert.Equal(t, "8086", GetPciVendorID(ManufacturerIntel))
	assert.True(t, IsKnownAcceleratableManufacturer(ManufacturerIntel))
	assert.Contains(t, GetAcceleratablePciVendorIDs(), "8086")
	assert.Equal(t, "1e27", GetPciVendorID(ManufacturerDenglin))
	assert.True(t, IsKnownAcceleratableManufacturer(ManufacturerDenglin))
	assert.Contains(t, GetAcceleratablePciVendorIDs(), "1e27")
	assert.Equal(t, "1ee0", GetPciVendorID(ManufacturerBiren))
	assert.True(t, IsKnownAcceleratableManufacturer(ManufacturerBiren))
	assert.Contains(t, GetAcceleratablePciVendorIDs(), "1ee0")
	assert.Equal(t, "1e36", GetPciVendorID(ManufacturerEnflame))
	assert.True(t, IsKnownAcceleratableManufacturer(ManufacturerEnflame))
	assert.Contains(t, GetAcceleratablePciVendorIDs(), "1e36")
	assert.Equal(t, "1d22,2057", GetPciVendorID(ManufacturerKunlunxin))
	assert.Equal(t, []string{"1d22", "2057"}, GetPciVendorIDs(ManufacturerKunlunxin))
	assert.True(t, IsKnownAcceleratableManufacturer(ManufacturerKunlunxin))
	assert.Contains(t, GetAcceleratablePciVendorIDs(), "1d22")
	assert.Contains(t, GetAcceleratablePciVendorIDs(), "2057")
	assert.NotContains(t, GetAcceleratablePciClassPrefixes(), "0780")
	assert.Contains(t, GetNfdPciClassWhitelist(), "0780")
	assert.True(t, RequiresScopedPciPresenceLabel(ManufacturerKunlunxin))

	cases := []struct {
		name         string
		manufacturer string
		want         []string
	}{
		{
			name:         "intel restricts matching to display controllers",
			manufacturer: ManufacturerIntel,
			want:         []string{"03"},
		},
		{
			name:         "kunlunxin scopes matching to 0780 communication and accelerator classes",
			manufacturer: ManufacturerKunlunxin,
			want:         []string{"0780", "03", "0b", "12"},
		},
		{
			name:         "nvidia keeps the default acceleratable class prefixes",
			manufacturer: ManufacturerNVIDIA,
			want:         defaultPrefixes,
		},
		{
			name:         "amd keeps the default acceleratable class prefixes",
			manufacturer: ManufacturerAMD,
			want:         defaultPrefixes,
		},
		{
			name:         "ascend keeps the default acceleratable class prefixes",
			manufacturer: ManufacturerAscend,
			want:         defaultPrefixes,
		},
		{
			name:         "unknown manufacturer returns nil",
			manufacturer: "not-a-manufacturer",
			want:         nil,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := GetPciClassPrefixes(c.manufacturer)
			assert.Equal(t, c.want, got)
			// Mutating the returned slice must not affect subsequent calls.
			if len(got) > 0 {
				got[0] = "ff"
				assert.Equal(t, c.want, GetPciClassPrefixes(c.manufacturer))
			}
		})
	}

	// Every known manufacturer without a scoped class override keeps all four default PCI class prefixes.
	for _, m := range GetKnownAcceleratableManufacturers() {
		switch m {
		case ManufacturerIntel:
			assert.Equal(t, []string{"03"}, GetPciClassPrefixes(m))
		case ManufacturerKunlunxin:
			assert.Equal(t, []string{"0780", "03", "0b", "12"}, GetPciClassPrefixes(m))
		default:
			assert.Equal(t, defaultPrefixes, GetPciClassPrefixes(m), "manufacturer %s", m)
		}
	}

	assert.Equal(t, NodeIntelPCIPresentLabelKey, GetPciPresentLabelKey(ManufacturerIntel))
	assert.Equal(t, "feature.gpustack.ai/pci-kunlunxin.present", GetPciPresentLabelKey(ManufacturerKunlunxin))
	assert.Equal(t, "feature.gpustack.ai/pci-nvidia.present", GetPciPresentLabelKey(ManufacturerNVIDIA))
	assert.Empty(t, GetPciPresentLabelKey("not-a-manufacturer"))
}

func TestApplyPciVendorIDOverrides(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want map[string]string
	}{
		{
			name: "unset env preserves defaults",
			env:  map[string]string{},
			want: map[string]string{
				ManufacturerNVIDIA: "10de",
				ManufacturerAMD:    "1002",
			},
		},
		{
			name: "single and multi-vendor overrides replace defaults verbatim",
			env: map[string]string{
				"GPUSTACK_NVIDIA_PCI_VENDOR_ID": "1d22,2057",
				"GPUSTACK_AMD_PCI_VENDOR_ID":    "1003",
			},
			want: map[string]string{
				ManufacturerNVIDIA: "1d22,2057",
				ManufacturerAMD:    "1003",
			},
		},
		{
			name: "empty and whitespace-only overrides preserve defaults",
			env: map[string]string{
				"GPUSTACK_NVIDIA_PCI_VENDOR_ID": "",
				"GPUSTACK_AMD_PCI_VENDOR_ID":    "   ",
			},
			want: map[string]string{
				ManufacturerNVIDIA: "10de",
				ManufacturerAMD:    "1002",
			},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dst := map[string]string{
				ManufacturerNVIDIA: "10de",
				ManufacturerAMD:    "1002",
			}
			applyPciVendorIDOverrides(
				dst,
				[]string{ManufacturerNVIDIA, ManufacturerAMD},
				func(k string) (string, bool) {
					v, ok := c.env[k]
					return v, ok
				},
			)
			assert.Equal(t, c.want, dst)
		})
	}
}

func TestGetPciVendorIDs(t *testing.T) {
	cases := []struct {
		name         string
		overrides    map[string]string
		manufacturer string
		wantRaw      string
		wantIDs      []string
	}{
		{
			name:         "single default vendor ID",
			manufacturer: ManufacturerNVIDIA,
			wantRaw:      "10de",
			wantIDs:      []string{"10de"},
		},
		{
			name:         "comma-separated multi-vendor IDs preserve raw string and split in order",
			overrides:    map[string]string{ManufacturerNVIDIA: "1d22,2057"},
			manufacturer: ManufacturerNVIDIA,
			wantRaw:      "1d22,2057",
			wantIDs:      []string{"1d22", "2057"},
		},
		{
			name:         "whitespace empty tokens and duplicates collapse preserving first-seen order",
			overrides:    map[string]string{ManufacturerAMD: " 2057 , , 1d22 , 2057 ,  "},
			manufacturer: ManufacturerAMD,
			wantRaw:      " 2057 , , 1d22 , 2057 ,  ",
			wantIDs:      []string{"2057", "1d22"},
		},
		{
			name:         "trailing comma with single token returns one ID",
			overrides:    map[string]string{ManufacturerAMD: " 1002 , "},
			manufacturer: ManufacturerAMD,
			wantRaw:      " 1002 , ",
			wantIDs:      []string{"1002"},
		},
		{
			name:         "only commas and whitespace returns nil",
			overrides:    map[string]string{ManufacturerAMD: " , , "},
			manufacturer: ManufacturerAMD,
			wantRaw:      " , , ",
			wantIDs:      nil,
		},
		{
			name:         "empty override returns nil",
			overrides:    map[string]string{ManufacturerAMD: ""},
			manufacturer: ManufacturerAMD,
			wantRaw:      "",
			wantIDs:      nil,
		},
		{
			name:         "unknown manufacturer returns nil",
			manufacturer: "not-a-manufacturer",
			wantRaw:      "",
			wantIDs:      nil,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if c.overrides != nil {
				restore := ApplyPciVendorIDOverridesForTest(c.overrides)
				defer restore()
			}
			assert.Equal(t, c.wantRaw, GetPciVendorID(c.manufacturer))
			assert.Equal(t, c.wantIDs, GetPciVendorIDs(c.manufacturer))
		})
	}
}

func TestGetAcceleratablePciVendorIDs(t *testing.T) {
	defaultIDs := GetAcceleratablePciVendorIDs()
	assert.IsIncreasing(t, defaultIDs)
	for _, m := range GetKnownAcceleratableManufacturers() {
		for _, id := range GetPciVendorIDs(m) {
			assert.Contains(t, defaultIDs, id, "manufacturer %s vendor ID %s", m, id)
		}
	}

	nvidiaOrig := GetPciVendorID(ManufacturerNVIDIA)
	amdOrig := GetPciVendorID(ManufacturerAMD)

	cases := []struct {
		name           string
		overrides      map[string]string
		wantContains   []string
		wantNotContain []string
	}{
		{
			name:           "multi-vendor override expands and deduplicates against existing IDs",
			overrides:      map[string]string{ManufacturerNVIDIA: " fff1 , fff2 , " + amdOrig + " , fff1 "},
			wantContains:   []string{"fff1", "fff2", amdOrig},
			wantNotContain: []string{nvidiaOrig},
		},
		{
			name:           "empty override omits blank tokens",
			overrides:      map[string]string{ManufacturerNVIDIA: " , "},
			wantNotContain: []string{"", nvidiaOrig},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			restore := ApplyPciVendorIDOverridesForTest(c.overrides)
			defer restore()

			got := GetAcceleratablePciVendorIDs()
			assert.IsIncreasing(t, got)
			for _, id := range c.wantContains {
				assert.Contains(t, got, id)
			}
			for _, id := range c.wantNotContain {
				assert.NotContains(t, got, id)
			}
		})
	}
}

func TestGetNfdPciClassWhitelist(t *testing.T) {
	t.Run("contains default and per-manufacturer class prefixes sorted without duplicates and returns a copy", func(t *testing.T) {
		got := GetNfdPciClassWhitelist()
		assert.IsIncreasing(t, got)
		for _, prefix := range GetAcceleratablePciClassPrefixes() {
			assert.Contains(t, got, prefix)
		}
		for _, m := range GetKnownAcceleratableManufacturers() {
			for _, prefix := range GetPciClassPrefixes(m) {
				assert.Contains(t, got, prefix, "manufacturer %s class prefix %s", m, prefix)
			}
		}

		origFirst := got[0]
		got[0] = "ff"
		assert.Equal(t, origFirst, GetNfdPciClassWhitelist()[0])
	})

	t.Run("unions deduplicates and sorts 2-hex and 4-hex scoped prefixes verbatim", func(t *testing.T) {
		orig := _ManufacturerPciClassPrefixesMap
		_ManufacturerPciClassPrefixesMap = map[string][]string{
			ManufacturerIntel: {"03"},
			"scoped-example":  {"0780", "03", "0b", "12", ""},
		}
		defer func() { _ManufacturerPciClassPrefixesMap = orig }()

		got := GetNfdPciClassWhitelist()
		assert.IsIncreasing(t, got)
		assert.Contains(t, got, "0780")
		for _, prefix := range GetAcceleratablePciClassPrefixes() {
			assert.Contains(t, got, prefix)
		}
		assert.NotContains(t, got, "")
	})
}

func TestRequiresScopedPciPresenceLabel(t *testing.T) {
	t.Run("matches class-scoping or multi-vendor contract across all known manufacturers", func(t *testing.T) {
		defaultPrefixes := GetAcceleratablePciClassPrefixes()
		for _, m := range GetKnownAcceleratableManufacturers() {
			want := len(GetPciVendorIDs(m)) > 1 || !slices.Equal(GetPciClassPrefixes(m), defaultPrefixes)
			assert.Equal(t, want, RequiresScopedPciPresenceLabel(m), "manufacturer %s", m)
		}
		assert.True(t, RequiresScopedPciPresenceLabel(ManufacturerIntel))
		assert.False(t, RequiresScopedPciPresenceLabel("not-a-manufacturer"))
	})

	cases := []struct {
		name         string
		overrides    map[string]string
		manufacturer string
		want         bool
	}{
		{
			name:         "single vendor override keeps non-intel unscoped",
			overrides:    map[string]string{ManufacturerNVIDIA: "fff1"},
			manufacturer: ManufacturerNVIDIA,
			want:         false,
		},
		{
			name:         "duplicate-only comma override collapses to single vendor and stays unscoped",
			overrides:    map[string]string{ManufacturerNVIDIA: "fff1, fff1"},
			manufacturer: ManufacturerNVIDIA,
			want:         false,
		},
		{
			name:         "trailing comma single vendor override stays unscoped",
			overrides:    map[string]string{ManufacturerNVIDIA: "fff1,"},
			manufacturer: ManufacturerNVIDIA,
			want:         false,
		},
		{
			name:         "multi-vendor override requires scoped presence label",
			overrides:    map[string]string{ManufacturerNVIDIA: "fff1,fff2"},
			manufacturer: ManufacturerNVIDIA,
			want:         true,
		},
		{
			name:         "multi-vendor override with whitespace requires scoped presence label",
			overrides:    map[string]string{ManufacturerAMD: " fff1 , fff2 "},
			manufacturer: ManufacturerAMD,
			want:         true,
		},
		{
			name:         "class-scoped manufacturer with multi-vendor override remains scoped",
			overrides:    map[string]string{ManufacturerIntel: "8086,8087"},
			manufacturer: ManufacturerIntel,
			want:         true,
		},
		{
			name:         "unknown manufacturer with override remains false",
			overrides:    map[string]string{"not-a-manufacturer": "fff1,fff2"},
			manufacturer: "not-a-manufacturer",
			want:         false,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			restore := ApplyPciVendorIDOverridesForTest(c.overrides)
			defer restore()

			assert.Equal(t, c.want, RequiresScopedPciPresenceLabel(c.manufacturer))
		})
	}
}

func TestAcceleratablePartitionedResourceNames(t *testing.T) {
	// The physical-partition family mirrors the logical one: a coarse device-plugin
	// token key, a fine-grained node-capacity counting key, and a variable-tailed
	// per-profile key whose segment prefix is the manufacturer's own partitioning name.
	assert.Equal(t, core.ResourceName("nvidia.com/gpu.partitioned"),
		GetAcceleratableResourceName(ManufacturerNVIDIA, workercore.DeviceAllocationModePartitioned))
	assert.Equal(t, core.ResourceName("nvidia.com/gpu.partitioned.units"),
		GetAcceleratablePartitionedUnitsResourceName(ManufacturerNVIDIA))
	assert.Equal(t, core.ResourceName("nvidia.com/gpu.partitioned.mig-3g.40gb"),
		GetAcceleratablePartitionedProfileResourceName(ManufacturerNVIDIA, "3g.40gb"))

	// A manufacturer without hardware partitioning has no kind, so it advertises no
	// key of this family at all.
	assert.Empty(t, GetAcceleratableResourceName(ManufacturerAMD, workercore.DeviceAllocationModePartitioned))
	assert.Empty(t, GetAcceleratablePartitionedUnitsResourceName(ManufacturerAMD))
	assert.Empty(t, GetAcceleratablePartitionedProfileResourceName(ManufacturerAMD, "3g.40gb"))
	assert.Empty(t, GetAcceleratablePartitionedProfileResourceName("example", "3g.40gb"))
}

func TestGetAcceleratablePartitionedProfileResourceName(t *testing.T) {
	longProfile := strings.Repeat("a", 64)

	cases := []struct {
		name    string
		profile string
		want    core.ResourceName
	}{
		{"dotted profile", "3g.40gb", "nvidia.com/gpu.partitioned.mig-3g.40gb"},
		{"whole card profile", "7g.80gb", "nvidia.com/gpu.partitioned.mig-7g.80gb"},
		{"empty profile", "", ""},
		// A "+" variant is not a valid resource-name character; the profile is
		// excluded rather than rewritten to something key-safe.
		{"plus variant", "1g.10gb+me", ""},
		{"plus all variant", "1g.10gb+me.all", ""},
		// The part after "/" is limited to 63 characters.
		{"over the length limit", longProfile, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := GetAcceleratablePartitionedProfileResourceName(ManufacturerNVIDIA, c.profile)
			assert.Equal(t, c.want, got)
			if got != "" {
				assert.Empty(t, validation.IsQualifiedName(string(got)),
					"every generated key must pass resource-name validation")
			}
		})
	}
}

func TestNormalizePartitionedProfileName(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"bare geometry passes through", "1c.12g", "1c.12g"},
		{"vendor feature prefix is dropped", "MIG 1c.12g", "1c.12g"},
		{"several prefix words are dropped", "PPU MIG 1c.12g", "1c.12g"},
		{"surrounding whitespace is trimmed", "  1c.12g\t", "1c.12g"},
		{"inner whitespace runs are one separator", "mig \t 1c.12g", "1c.12g"},
		{"case is folded", "1C.12G", "1c.12g"},
		// A lone field is taken as the geometry: nothing here knows a vendor's prefix
		// words, so a prefix with no geometry behind it is indistinguishable from a
		// geometry. It normalizes consistently on both ends of the round trip, which is
		// what the transform owes its callers.
		{"a lone prefix word is taken as the geometry", "MIG ", "mig"},
		{"whitespace only normalizes to empty", " \t ", ""},
		{"empty stays empty", "", ""},
		// Characters are never rewritten to make a name key-safe: an unusable name is
		// rejected by the caller instead, so a key always maps back to its profile.
		{"invalid characters are kept, not rewritten", "1c.12g+me", "1c.12g+me"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, NormalizePartitionedProfileName(c.in))
		})
	}
}

func TestNormalizePartitionedProfileNameRoundTrip(t *testing.T) {
	// The published key carries the normalized name, and PartitionedProfileOf must
	// return exactly what a driver-name match is performed against.
	profile := NormalizePartitionedProfileName("MIG 3G.40GB")
	key := GetAcceleratablePartitionedProfileResourceName(ManufacturerNVIDIA, profile)
	assert.Equal(t, core.ResourceName("nvidia.com/gpu.partitioned.mig-3g.40gb"), key)

	got, ok := PartitionedProfileOf(key)
	assert.True(t, ok)
	assert.Equal(t, profile, got)
	assert.Equal(t, profile, NormalizePartitionedProfileName(got))
}

func TestPublishPartitionedProfileName(t *testing.T) {
	cases := []struct {
		name         string
		manufacturer string
		in           string
		want         string
	}{
		{"a separator-less geometry gains the separator", ManufacturerTHead, "4g48gb", "4g.48gb"},
		{"a whole-card geometry gains it too", ManufacturerTHead, "8g96gb", "8g.96gb"},
		{"multi-digit numbers stay whole", ManufacturerTHead, "16g192gb", "16g.192gb"},
		// Idempotent, so a caller holding either spelling gets the published one.
		{"an already published name is unchanged", ManufacturerTHead, "4g.48gb", "4g.48gb"},
		// Another shape is published as written rather than guessed at.
		{"a compute-slice geometry is untouched", ManufacturerTHead, "1c.12g", "1c.12g"},
		{"a memory-engine suffix is untouched", ManufacturerTHead, "4g48gb+me", "4g48gb+me"},
		{"a nameless profile stays empty", ManufacturerTHead, "", ""},
		// NVIDIA writes the separator itself, so its published keys must not move a byte.
		{"a manufacturer writing the separator is never touched", ManufacturerNVIDIA, "3g.40gb", "3g.40gb"},
		{"nor is one of its names in the other shape", ManufacturerNVIDIA, "4g48gb", "4g48gb"},
		{"an unresolved manufacturer is a pass-through", "", "4g48gb", "4g48gb"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, PublishPartitionedProfileName(c.manufacturer, c.in))
		})
	}
}

func TestVendorPartitionedProfileName(t *testing.T) {
	cases := []struct {
		name         string
		manufacturer string
		in           string
		want         string
	}{
		{"a published geometry loses the separator", ManufacturerTHead, "4g.48gb", "4g48gb"},
		{"a whole-card geometry loses it too", ManufacturerTHead, "8g.96gb", "8g96gb"},
		{"multi-digit numbers stay whole", ManufacturerTHead, "16g.192gb", "16g192gb"},
		{"an already vendor-spelled name is unchanged", ManufacturerTHead, "4g48gb", "4g48gb"},
		{"a compute-slice geometry is untouched", ManufacturerTHead, "1c.12g", "1c.12g"},
		{"a nameless profile stays empty", ManufacturerTHead, "", ""},
		// The reverse must leave NVIDIA alone above all: stripping its separator would
		// produce a name its own driver never reports, so no partition could be created.
		{"a manufacturer writing the separator keeps it", ManufacturerNVIDIA, "3g.40gb", "3g.40gb"},
		{"an unresolved manufacturer is a pass-through", "", "4g.48gb", "4g.48gb"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, VendorPartitionedProfileName(c.manufacturer, c.in))
		})
	}
}

func TestPartitionedProfileNameBoundaryRoundTrip(t *testing.T) {
	// What the detector normalizes out of the vendor library, per manufacturer, and the key
	// each one must publish. The round trip below is the contract the whole boundary rests
	// on: a name that cannot come back is a key that admits a request allocation can never
	// match.
	cases := []struct {
		name         string
		manufacturer string
		vendorName   string
		key          core.ResourceName
	}{
		{
			name:         "a separator-less vendor publishes the separator",
			manufacturer: ManufacturerTHead,
			vendorName:   NormalizePartitionedProfileName("MIG 4g48gb"),
			key:          "alibabacloud.com/ppu.partitioned.mig-4g.48gb",
		},
		{
			name:         "its whole-card profile too",
			manufacturer: ManufacturerTHead,
			vendorName:   NormalizePartitionedProfileName("MIG 8g96gb"),
			key:          "alibabacloud.com/ppu.partitioned.mig-8g.96gb",
		},
		{
			name:         "a manufacturer writing the separator keeps its key byte-identical",
			manufacturer: ManufacturerNVIDIA,
			vendorName:   "3g.40gb",
			key:          "nvidia.com/gpu.partitioned.mig-3g.40gb",
		},
		{
			name:         "a profile of another shape survives untouched",
			manufacturer: ManufacturerTHead,
			vendorName:   NormalizePartitionedProfileName("MIG 1c.12g"),
			key:          "alibabacloud.com/ppu.partitioned.mig-1c.12g",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.key, GetAcceleratablePartitionedProfileResourceName(c.manufacturer, c.vendorName),
				"the key a detector publishes from the vendor's own name")

			// A request written with the published name yields the same key, so the two ends
			// of the boundary cannot address different resources.
			published, ok := PartitionedProfileOf(c.key)
			assert.True(t, ok)
			assert.Equal(t, c.key, GetAcceleratablePartitionedProfileResourceName(c.manufacturer, published),
				"the key rebuilt from the published name")

			// And the key resolves back to exactly the vendor's name, which is what the
			// Devices ledger, the ownership marker and the driver seam are keyed by.
			vendor, ok := VendorPartitionedProfileOf(c.key)
			assert.True(t, ok)
			assert.Equal(t, c.vendorName, vendor)
		})
	}
}

func TestVendorPartitionedProfileOf(t *testing.T) {
	cases := []struct {
		name    string
		in      core.ResourceName
		profile string
		ok      bool
	}{
		{"a published thead key resolves to the vendor name", "alibabacloud.com/ppu.partitioned.mig-4g.48gb", "4g48gb", true},
		{"a key already carrying the vendor name resolves to itself", "alibabacloud.com/ppu.partitioned.mig-4g48gb", "4g48gb", true},
		{"an nvidia key keeps its separator", "nvidia.com/gpu.partitioned.mig-3g.40gb", "3g.40gb", true},
		{"a profile of another shape is untouched", "alibabacloud.com/ppu.partitioned.mig-1c.12g", "1c.12g", true},
		{"the counting key is not a profile", "alibabacloud.com/ppu.partitioned.units", "", false},
		{"the coarse token key is not a profile", "alibabacloud.com/ppu.partitioned", "", false},
		{"an unknown base is not a profile", "example.com/foo.partitioned.mig-4g.48gb", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			profile, ok := VendorPartitionedProfileOf(c.in)
			assert.Equal(t, c.ok, ok)
			assert.Equal(t, c.profile, profile)
		})
	}
}

func TestPartitionedProfileOf(t *testing.T) {
	cases := []struct {
		name    string
		in      core.ResourceName
		profile string
		ok      bool
	}{
		{"dotted profile", "nvidia.com/gpu.partitioned.mig-3g.40gb", "3g.40gb", true},
		{"counting key is not a profile", "nvidia.com/gpu.partitioned.units", "", false},
		{"coarse token key is not a profile", "nvidia.com/gpu.partitioned", "", false},
		{"empty profile", "nvidia.com/gpu.partitioned.mig-", "", false},
		{"unknown base", "example.com/foo.partitioned.mig-3g.40gb", "", false},
		{"manufacturer without a kind", "amd.com/gpu.partitioned.mig-3g.40gb", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			profile, ok := PartitionedProfileOf(c.in)
			assert.Equal(t, c.ok, ok)
			assert.Equal(t, c.profile, profile)
		})
	}
}

func TestResourceFamilyOf(t *testing.T) {
	cases := []struct {
		name string
		in   core.ResourceName
		want ResourceFamily
	}{
		{"exclusive", "nvidia.com/gpu", ResourceFamilyExclusive},
		{"exclusive ascend", "huawei.com/npu", ResourceFamilyExclusive},
		{"exclusive intel", "intel.com/gpu", ResourceFamilyExclusive},
		{"shared intel", "intel.com/gpu.shared", ResourceFamilyShared},
		{"visibility intel", "device.gpustack.ai/intel.visibility", ResourceFamilyVisibility},
		{"exclusive denglin", "denglinai.com/gpu", ResourceFamilyExclusive},
		{"shared denglin", "denglinai.com/gpu.shared", ResourceFamilyShared},
		{"visibility denglin", "device.gpustack.ai/denglin.visibility", ResourceFamilyVisibility},
		{"exclusive biren", "birentech.com/gpu", ResourceFamilyExclusive},
		{"shared biren", "birentech.com/gpu.shared", ResourceFamilyShared},
		{"visibility biren", "device.gpustack.ai/biren.visibility", ResourceFamilyVisibility},
		{"exclusive enflame", "enflame.com/gcu", ResourceFamilyExclusive},
		{"shared enflame", "enflame.com/gcu.shared", ResourceFamilyShared},
		{"visibility enflame", "device.gpustack.ai/enflame.visibility", ResourceFamilyVisibility},
		{"exclusive kunlunxin", "kunlunxin.com/xpu", ResourceFamilyExclusive},
		{"shared kunlunxin", "kunlunxin.com/xpu.shared", ResourceFamilyShared},
		{"visibility kunlunxin", "device.gpustack.ai/kunlunxin.visibility", ResourceFamilyVisibility},
		{"shared", "nvidia.com/gpu.shared", ResourceFamilyShared},
		{"sliced token", "nvidia.com/gpu.sliced", ResourceFamilySliced},
		{"sliced units", "nvidia.com/gpu.sliced.units", ResourceFamilySliced},
		{"sliced cores percentage", "nvidia.com/gpu.sliced.cores-percentage", ResourceFamilySliced},
		{"sliced memory percentage", "nvidia.com/gpu.sliced.memory-percentage", ResourceFamilySliced},
		{"sliced memory mib", "nvidia.com/gpu.sliced.memory-mib", ResourceFamilySliced},
		{"partitioned token", "nvidia.com/gpu.partitioned", ResourceFamilyPartitioned},
		{"partitioned units", "nvidia.com/gpu.partitioned.units", ResourceFamilyPartitioned},
		{"partitioned profile", "nvidia.com/gpu.partitioned.mig-3g.40gb", ResourceFamilyPartitioned},
		{"visibility", "device.gpustack.ai/nvidia.visibility", ResourceFamilyVisibility},
		{"visibility of an unknown manufacturer", "device.gpustack.ai/example.visibility", ResourceFamilyNone},
		{"credits", "credits.gpustack.ai/nvidia", ResourceFamilyNone},
		{"unknown base", "example.com/foo", ResourceFamilyNone},
		{"unknown base sliced", "example.com/foo.sliced", ResourceFamilyNone},
		{"unknown base partitioned", "example.com/foo.partitioned", ResourceFamilyNone},
		{"unrecognized sliced sub-key", "nvidia.com/gpu.sliced.bogus", ResourceFamilyNone},
		{"unrecognized partitioned sub-key", "nvidia.com/gpu.partitioned.bogus", ResourceFamilyNone},
		{"empty per-profile tail", "nvidia.com/gpu.partitioned.mig-", ResourceFamilyNone},
		{"plain cpu", "cpu", ResourceFamilyNone},
		{"empty", "", ResourceFamilyNone},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, ResourceFamilyOf(c.in))
		})
	}
}

func TestIsKnownAcceleratableResourceName(t *testing.T) {
	cases := []struct {
		name string
		in   core.ResourceName
		want bool
	}{
		{"exclusive", "nvidia.com/gpu", true},
		{"shared", "nvidia.com/gpu.shared", true},
		{"sliced units", "nvidia.com/gpu.sliced.units", true},
		{"sliced card", "nvidia.com/gpu.sliced", true},
		// The predicate answers "is this one of ours" through the same classifier that answers
		// "which one", so a family cannot be known to one caller and unknown to the other.
		{"partitioned card", "nvidia.com/gpu.partitioned", true},
		{"partitioned units", "nvidia.com/gpu.partitioned.units", true},
		{"partitioned profile", "nvidia.com/gpu.partitioned.mig-3g.40gb", true},
		{"partitioned profile unknown base", "example.com/foo.partitioned.mig-3g.40gb", false},
		{"partitioned profile empty suffix", "nvidia.com/gpu.partitioned.mig-", false},
		{"sliced cores-percentage", "nvidia.com/gpu.sliced.cores-percentage", true},
		{"amd exclusive", "amd.com/gpu", true},
		{"unknown", "example.com/foo", false},
		{"credits is not a device resource", "credits.gpustack.ai/nvidia", false},
		{"sidecar visibility is not an accelerator mode", "device.gpustack.ai/nvidia.visibility", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, IsKnownAcceleratableResourceName(c.in))
		})
	}
}

// TestSlicedResourceDenominatorInvariants pins the global credits denominator D
// invariants required by the normalization model: every power-of-two partition
// size up to the maximum divides D evenly (so per-slice unit values are exact
// integers), and 1/D is representable cleanly in nano (so the Kueue credits
// factor 1/D is exact).
func TestSlicedResourceDenominatorInvariants(t *testing.T) {
	assert.Equal(t, int64(1_600_000), int64(ResourceMaxUnits), "D = 2^9 * 5^5")
	assert.Equal(t, int64(512), int64(SlicedResourceMaxSize), "max partitions")

	// D must divide evenly by every per-mode max size so per-slice/per-ownership
	// unit values are exact integers.
	assert.Zerof(t, ResourceMaxUnits%SharedResourceMaxSize, "D %% %d must be 0", SharedResourceMaxSize)
	for _, size := range _SlicedResourceSizes {
		assert.Zerof(t, ResourceMaxUnits%size,
			"D %% %d must be 0 for exact per-slice units", size)
	}
	// D must divide evenly by 100 so the memory-1% slice step D/100 is an exact
	// integer for the per-card VRAM-percentage keys (the 5^5 factor provides this).
	assert.Zero(t, ResourceMaxUnits%100, "D %% 100 must be 0 for integer memory-1% units")
	assert.Zero(t, int64(1e9)%ResourceMaxUnits, "1/D must be nano-clean")
}

func TestCreditsPerAcceleratorInvariants(t *testing.T) {
	assert.Equal(t, int64(1_600_000), int64(CreditsPerAccelerator), "B = D = 1600000")

	// B must divide evenly by every per-mode max size so the per-mode credit
	// magnitudes (shared B/10, sliced B/size) are exact integers and Kueue's
	// ResourceValue int64 ceil never rounds them up.
	assert.Zerof(t, CreditsPerAccelerator%SharedResourceMaxSize,
		"B %% %d must be 0", SharedResourceMaxSize)
	for _, size := range _SlicedResourceSizes {
		assert.Zerof(t, CreditsPerAccelerator%size,
			"B %% %d must be 0 for integer per-slice credits", size)
	}
}

func TestAcceleratorsToCredits(t *testing.T) {
	cases := []struct {
		name     string
		cards    string
		expected string
	}{
		{name: "1 card", cards: "1", expected: "1600k"},
		{name: "4 cards", cards: "4", expected: "6400k"},
		{name: "0 cards", cards: "0", expected: "0"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q, err := resource.ParseQuantity(c.cards)
			assert.NoError(t, err)
			got := AcceleratorsToCredits(q)
			assert.Equal(t, c.expected, got.String())
		})
	}
}

func TestCreditsToAccelerators(t *testing.T) {
	cases := []struct {
		name     string
		credits  string
		expected string
	}{
		{name: "whole card", credits: "1600000", expected: "1"},
		{name: "four cards", credits: "6400000", expected: "4"},
		{name: "1/8 slice", credits: "200000", expected: "125m"},
		{name: "2/8 slice", credits: "400000", expected: "250m"},
		{name: "29 1/8 slices", credits: "5800000", expected: "3625m"},
		{name: "smallest slice (1/512)", credits: "3125", expected: "1953u"},
		{name: "zero", credits: "0", expected: "0"},
		// Misconfigured fractional credit: Value() ceils like Kueue's ResourceValue
		// (199999.5 → 200000) before the divide, so the card view stays consistent.
		{name: "fractional credit ceils", credits: "199999500m", expected: "125m"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			q, err := resource.ParseQuantity(c.credits)
			assert.NoError(t, err)
			got := CreditsToAccelerators(q)
			assert.Equal(t, c.expected, got.String())
		})
	}
}

// TestCreditsRoundTrip pins that whole-card counts survive the credits↔cards
// round trip exactly.
func TestCreditsRoundTrip(t *testing.T) {
	for _, cards := range []string{"1", "2", "4", "8"} {
		q, err := resource.ParseQuantity(cards)
		assert.NoError(t, err)
		got := CreditsToAccelerators(AcceleratorsToCredits(q))
		assert.Equal(t, cards, got.String(), "round trip for %s cards", cards)
	}
}

func TestIsValidSlicedPartitions(t *testing.T) {
	cases := []struct {
		n    int64
		want bool
	}{
		{0, false},
		{1, false}, // below the minimum of 2 (a single slice is a whole card)
		{2, true},
		{3, false}, // not a power of two
		{8, true},
		{16, true},
		{512, true},   // the maximum
		{1024, false}, // above SlicedResourceMaxSize
		{-8, false},
	}
	for _, c := range cases {
		assert.Equalf(t, c.want, IsValidSlicedPartitions(c.n), "IsValidSlicedPartitions(%d)", c.n)
	}
}

func TestQuantityToSliceCount(t *testing.T) {
	cases := []struct {
		name     string
		quantity string
		sliced   int64
		expected string
	}{
		{
			name:     "1: sliced 0",
			quantity: "1",
			sliced:   0,
			expected: "1",
		},
		{
			name:     "1.5: sliced 1",
			quantity: "1.5",
			sliced:   1,
			expected: "1",
		},
		{
			name:     "1: sliced 2",
			quantity: "1",
			sliced:   2,
			expected: "2",
		},
		{
			name:     "0.5: sliced 4",
			quantity: "0.5",
			sliced:   4,
			expected: "2",
		},
		{
			name:     "0.25: sliced 8",
			quantity: "0.25",
			sliced:   8,
			expected: "2",
		},
		{
			name:     "0.125: sliced 16",
			quantity: "0.125",
			sliced:   16,
			expected: "2",
		},
		{
			name:     "1: sliced 512",
			quantity: "1",
			sliced:   512,
			expected: "512",
		},
	}
	for _, cs := range cases {
		t.Run(cs.name, func(t *testing.T) {
			q, err := resource.ParseQuantity(cs.quantity)
			assert.NoError(t, err)
			scaled := QuantityToSliceCount(q, cs.sliced)
			assert.Equal(t, cs.expected, scaled.String())
		})
	}
}

func TestQuantityToAlignedValue(t *testing.T) {
	cases := []struct {
		name     string
		quantity string
		sliced   int64
		expected string
	}{
		{
			name:     "1: sliced 0",
			quantity: "1",
			sliced:   0,
			expected: "1",
		},
		{
			name:     "1.5: sliced 1",
			quantity: "1.5",
			sliced:   1,
			expected: "2400k",
		},
		{
			name:     "1: sliced 2",
			quantity: "1",
			sliced:   2,
			expected: "800k",
		},
		{
			name:     "1: sliced 4",
			quantity: "1",
			sliced:   4,
			expected: "400k",
		},
		{
			name:     "1: sliced 8",
			quantity: "1",
			sliced:   8,
			expected: "200k",
		},
		{
			name:     "1: sliced 16",
			quantity: "1",
			sliced:   16,
			expected: "100k",
		},
		{
			name:     "1: sliced 512",
			quantity: "1",
			sliced:   512,
			expected: "3125",
		},
	}
	for _, cs := range cases {
		t.Run(cs.name, func(t *testing.T) {
			q, err := resource.ParseQuantity(cs.quantity)
			assert.NoError(t, err)
			aligned := QuantityToAlignedValue(q, cs.sliced)
			assert.Equal(t, cs.expected, aligned.String())
		})
	}
}

func TestQuantityToOriginalValue(t *testing.T) {
	cases := []struct {
		name     string
		quantity string
		sliced   int64
		expected string
	}{
		{
			name:     "1: sliced 0",
			quantity: "1",
			sliced:   0,
			expected: "1",
		},
		{
			name:     "2400000: sliced 1",
			quantity: "2400000",
			sliced:   1,
			expected: "1500m",
		},
		{
			name:     "800000: sliced 2",
			quantity: "800000",
			sliced:   2,
			expected: "1",
		},
		{
			name:     "400000: sliced 4",
			quantity: "400000",
			sliced:   4,
			expected: "1",
		},
		{
			name:     "200000: sliced 8",
			quantity: "200000",
			sliced:   8,
			expected: "1",
		},
		{
			name:     "100000: sliced 16",
			quantity: "100000",
			sliced:   16,
			expected: "1",
		},
		{
			name:     "3125: sliced 512",
			quantity: "3125",
			sliced:   512,
			expected: "1",
		},
	}
	for _, cs := range cases {
		t.Run(cs.name, func(t *testing.T) {
			q, err := resource.ParseQuantity(cs.quantity)
			assert.NoError(t, err)
			original := QuantityToOriginalValue(q, cs.sliced)
			assert.Equal(t, cs.expected, original.String())
		})
	}
}

func TestApplyAcceleratableRuntimeNameOverrides(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want map[string]string
	}{
		{
			name: "unset env preserves defaults",
			env:  map[string]string{},
			want: map[string]string{
				ManufacturerNVIDIA: "nvidia",
				ManufacturerAMD:    "amd",
			},
		},
		{
			name: "explicit empty value clears default runtime name",
			env: map[string]string{
				"GPUSTACK_NVIDIA_ACCELERATABLE_RUNTIME_NAME": "",
				"GPUSTACK_AMD_ACCELERATABLE_RUNTIME_NAME":    "  ",
			},
			want: map[string]string{
				ManufacturerNVIDIA: "",
				ManufacturerAMD:    "",
			},
		},
		{
			name: "custom value overrides default and trims whitespace",
			env: map[string]string{
				"GPUSTACK_NVIDIA_ACCELERATABLE_RUNTIME_NAME": " nvidia-cdi ",
			},
			want: map[string]string{
				ManufacturerNVIDIA: "nvidia-cdi",
				ManufacturerAMD:    "amd",
			},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dst := map[string]string{
				ManufacturerNVIDIA: "nvidia",
				ManufacturerAMD:    "amd",
			}
			applyAcceleratableRuntimeNameOverrides(
				dst,
				[]string{ManufacturerNVIDIA, ManufacturerAMD},
				func(k string) (string, bool) {
					v, ok := c.env[k]
					return v, ok
				},
			)
			assert.Equal(t, c.want, dst)
		})
	}
}

func TestExternalSharedOverridesAndHelpers(t *testing.T) {
	cases := []struct {
		name             string
		env              map[string]string
		mfr              string
		wantEnabled      bool
		wantPatternB     bool
		wantResourceName core.ResourceName
	}{
		{
			name:             "unset env disables external shared",
			env:              map[string]string{},
			mfr:              ManufacturerNVIDIA,
			wantEnabled:      false,
			wantPatternB:     false,
			wantResourceName: "",
		},
		{
			name: "disabled ignores configured resource name",
			env: map[string]string{
				"GPUSTACK_NVIDIA_EXTERNAL_SHARED_ENABLED":       "false",
				"GPUSTACK_NVIDIA_EXTERNAL_SHARED_RESOURCE_NAME": "nvidia.com/gpu.shared",
			},
			mfr:              ManufacturerNVIDIA,
			wantEnabled:      false,
			wantPatternB:     false,
			wantResourceName: "",
		},
		{
			name: "invalid boolean defaults to disabled",
			env: map[string]string{
				"GPUSTACK_NVIDIA_EXTERNAL_SHARED_ENABLED":       "not-a-bool",
				"GPUSTACK_NVIDIA_EXTERNAL_SHARED_RESOURCE_NAME": "nvidia.com/gpu.shared",
			},
			mfr:              ManufacturerNVIDIA,
			wantEnabled:      false,
			wantPatternB:     false,
			wantResourceName: "",
		},
		{
			name: "pattern A with standard .shared resource name",
			env: map[string]string{
				"GPUSTACK_NVIDIA_EXTERNAL_SHARED_ENABLED":       "true",
				"GPUSTACK_NVIDIA_EXTERNAL_SHARED_RESOURCE_NAME": "nvidia.com/gpu.shared",
			},
			mfr:              ManufacturerNVIDIA,
			wantEnabled:      true,
			wantPatternB:     false,
			wantResourceName: "nvidia.com/gpu.shared",
		},
		{
			name: "pattern A with custom vendor resource name and whitespace",
			env: map[string]string{
				"GPUSTACK_METAX_EXTERNAL_SHARED_ENABLED":       " true ",
				"GPUSTACK_METAX_EXTERNAL_SHARED_RESOURCE_NAME": " metax-tech.com/shared-gpu ",
			},
			mfr:              ManufacturerMetaX,
			wantEnabled:      true,
			wantPatternB:     false,
			wantResourceName: "metax-tech.com/shared-gpu",
		},
		{
			name: "pattern B with empty resource name",
			env: map[string]string{
				"GPUSTACK_NVIDIA_EXTERNAL_SHARED_ENABLED": "TRUE",
			},
			mfr:              ManufacturerNVIDIA,
			wantEnabled:      true,
			wantPatternB:     true,
			wantResourceName: "nvidia.com/gpu",
		},
		{
			name: "pattern B with resource name equal to base",
			env: map[string]string{
				"GPUSTACK_ASCEND_EXTERNAL_SHARED_ENABLED":       "1",
				"GPUSTACK_ASCEND_EXTERNAL_SHARED_RESOURCE_NAME": "huawei.com/npu",
			},
			mfr:              ManufacturerAscend,
			wantEnabled:      true,
			wantPatternB:     true,
			wantResourceName: "huawei.com/npu",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			enabledMap, resMap, customToBase, configuredResMap, configuredToMfr := parseExternalSharedOverrides(
				GetKnownAcceleratableManufacturers(),
				func(k string) (string, bool) {
					v, ok := c.env[k]
					return v, ok
				},
			)
			restore := swapExternalSharedMaps(enabledMap, resMap, customToBase, configuredResMap, configuredToMfr)
			defer restore()

			assert.Equal(t, c.wantEnabled, IsExternalSharedEnabled(c.mfr))
			assert.Equal(t, c.wantPatternB, IsExternalSharedPatternB(c.mfr))
			assert.Equal(t, c.wantResourceName, GetExternalSharedResourceName(c.mfr))
			assert.False(t, IsExternalSharedEnabled("unknown-mfr"))
			assert.False(t, IsExternalSharedPatternB("unknown-mfr"))
			assert.Empty(t, GetExternalSharedResourceName("unknown-mfr"))
		})
	}

	t.Run("disabled custom resourceName stays in drain lookup without enabling shared classification", func(t *testing.T) {
		enabledMap, resMap, customToBase, configuredResMap, configuredToMfr := parseExternalSharedOverrides(
			GetKnownAcceleratableManufacturers(),
			func(k string) (string, bool) {
				if k == "GPUSTACK_METAX_EXTERNAL_SHARED_RESOURCE_NAME" {
					return "metax-tech.com/shared-gpu", true
				}
				return "", false
			},
		)
		restore := swapExternalSharedMaps(enabledMap, resMap, customToBase, configuredResMap, configuredToMfr)
		defer restore()

		assert.False(t, IsExternalSharedEnabled(ManufacturerMetaX))
		assert.Empty(t, GetExternalSharedResourceName(ManufacturerMetaX))
		assert.Equal(t, ResourceFamilyNone, ResourceFamilyOf("metax-tech.com/shared-gpu"))
		assert.Equal(t, core.ResourceName("metax-tech.com/shared-gpu"), GetConfiguredExternalSharedResourceName(ManufacturerMetaX))
		mfr, ok := ConfiguredExternalSharedManufacturer("metax-tech.com/shared-gpu")
		assert.True(t, ok)
		assert.Equal(t, ManufacturerMetaX, mfr)
	})

	t.Run("colliding or reserved resourceName overrides are ignored safely", func(t *testing.T) {
		restore := ApplyExternalSharedConfigForTest(map[string]ExternalSharedConfig{
			ManufacturerNVIDIA: {Enabled: true, ResourceName: "amd.com/gpu"},
			ManufacturerMetaX:  {Enabled: true, ResourceName: "nvidia.com/gpu.sliced.units"},
			ManufacturerAscend: {Enabled: true, ResourceName: "cpu"},
			ManufacturerAMD:    {Enabled: true, ResourceName: "vendor.com/shared-gpu"},
			ManufacturerIntel:  {Enabled: true, ResourceName: "vendor.com/shared-gpu"},
		})
		defer restore()

		// AMD base must not be hijacked into ResourceFamilyShared by NVIDIA's invalid override.
		assert.Equal(t, ResourceFamilyExclusive, ResourceFamilyOf("amd.com/gpu"))
		assert.False(t, IsExternalSharedEnabled(ManufacturerNVIDIA))
		assert.False(t, IsExternalSharedPatternB(ManufacturerNVIDIA))
		// Sliced sub-key must stay ResourceFamilySliced and MetaX must fail closed.
		assert.Equal(t, ResourceFamilySliced, ResourceFamilyOf("nvidia.com/gpu.sliced.units"))
		assert.False(t, IsExternalSharedEnabled(ManufacturerMetaX))
		// Core resource must stay ResourceFamilyNone and Ascend must fail closed.
		assert.Equal(t, ResourceFamilyNone, ResourceFamilyOf("cpu"))
		assert.False(t, IsExternalSharedEnabled(ManufacturerAscend))
		// First manufacturer alphabetically (amd) wins duplicate sharedRes; intel fails closed
		// rather than silently switching to Pattern B overcommit.
		mfr, ok := ManufacturerOfAcceleratableResource("vendor.com/shared-gpu")
		assert.True(t, ok)
		assert.Equal(t, ManufacturerAMD, mfr)
		assert.False(t, IsExternalSharedEnabled(ManufacturerIntel))
		assert.False(t, IsExternalSharedPatternB(ManufacturerIntel))
	})

	t.Run("IsGroupExternalShared reconciles rollout states consistently", func(t *testing.T) {
		extUnstamped := workercore.DevicesGroup{
			Manufacturer:  ManufacturerNVIDIA,
			AllocatorMode: workercore.DeviceAllocatorModeExternal,
		}
		extShared := workercore.DevicesGroup{
			Manufacturer:         ManufacturerNVIDIA,
			AllocatorMode:        workercore.DeviceAllocatorModeExternal,
			ExternalResourceMode: workercore.ExternalResourceModeShared,
		}
		managed := workercore.DevicesGroup{
			Manufacturer:         ManufacturerNVIDIA,
			AllocatorMode:        workercore.DeviceAllocatorModeManaged,
			ExternalResourceMode: workercore.ExternalResourceModeShared,
		}

		// Pattern B active: even unstamped External groups are treated as External Shared during rollout.
		restoreB := ApplyExternalSharedConfigForTest(map[string]ExternalSharedConfig{
			ManufacturerNVIDIA: {Enabled: true},
		})
		assert.True(t, IsGroupExternalShared(extUnstamped))
		assert.True(t, IsGroupExternalShared(extShared))
		assert.False(t, IsGroupExternalShared(managed))
		restoreB()

		// Pattern A active: only explicitly Shared groups are External Shared.
		restoreA := ApplyExternalSharedConfigForTest(map[string]ExternalSharedConfig{
			ManufacturerNVIDIA: {Enabled: true, ResourceName: "nvidia.com/gpu.shared"},
		})
		assert.False(t, IsGroupExternalShared(extUnstamped))
		assert.True(t, IsGroupExternalShared(extShared))
		restoreA()

		// Disabled (reverse rollout): stale ExternalResourceMode=Shared returns false.
		restoreOff := ApplyExternalSharedConfigForTest(nil)
		assert.False(t, IsGroupExternalShared(extShared))
		restoreOff()
	})
}

func TestExternalSharedClassificationAndBaseResource(t *testing.T) {
	t.Run("default base resource and manufacturer lookup", func(t *testing.T) {
		cases := []struct {
			name     string
			res      core.ResourceName
			wantBase core.ResourceName
			wantMfr  string
			wantOK   bool
		}{
			{"exclusive", "nvidia.com/gpu", "nvidia.com/gpu", ManufacturerNVIDIA, true},
			{"shared", "nvidia.com/gpu.shared", "nvidia.com/gpu", ManufacturerNVIDIA, true},
			{"sliced token", "nvidia.com/gpu.sliced", "nvidia.com/gpu", ManufacturerNVIDIA, true},
			{"sliced units", "nvidia.com/gpu.sliced.units", "nvidia.com/gpu", ManufacturerNVIDIA, true},
			{"sliced cores percentage", "nvidia.com/gpu.sliced.cores-percentage", "nvidia.com/gpu", ManufacturerNVIDIA, true},
			{"sliced memory percentage", "nvidia.com/gpu.sliced.memory-percentage", "nvidia.com/gpu", ManufacturerNVIDIA, true},
			{"sliced memory mib", "nvidia.com/gpu.sliced.memory-mib", "nvidia.com/gpu", ManufacturerNVIDIA, true},
			{"partitioned token", "nvidia.com/gpu.partitioned", "nvidia.com/gpu", ManufacturerNVIDIA, true},
			{"partitioned units", "nvidia.com/gpu.partitioned.units", "nvidia.com/gpu", ManufacturerNVIDIA, true},
			{"partitioned profile", "nvidia.com/gpu.partitioned.mig-3g.40gb", "nvidia.com/gpu", ManufacturerNVIDIA, true},
			{"visibility excluded", "device.gpustack.ai/nvidia.visibility", "", "", false},
			{"rdma excluded", "device.gpustack.ai/rdma", "", "", false},
			{"credits excluded", "credits.gpustack.ai/nvidia", "", "", false},
			{"cpu excluded", "cpu", "", "", false},
			{"unknown excluded", "example.com/foo", "", "", false},
		}
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				base, ok := BaseResourceOf(c.res)
				assert.Equal(t, c.wantOK, ok)
				assert.Equal(t, c.wantBase, base)

				mfr, mfrOK := ManufacturerOfAcceleratableResource(c.res)
				assert.Equal(t, c.wantOK, mfrOK)
				assert.Equal(t, c.wantMfr, mfr)
			})
		}
	})

	t.Run("pattern A custom shared resource classifies as shared", func(t *testing.T) {
		restore := ApplyExternalSharedConfigForTest(map[string]ExternalSharedConfig{
			ManufacturerMetaX: {
				Enabled:      true,
				ResourceName: "metax-tech.com/shared-gpu",
			},
			ManufacturerNVIDIA: {
				Enabled:      true,
				ResourceName: "nvidia.com/gpu.shared",
			},
		})
		defer restore()

		assert.True(t, IsExternalSharedEnabled(ManufacturerMetaX))
		assert.False(t, IsExternalSharedPatternB(ManufacturerMetaX))
		assert.Equal(t, core.ResourceName("metax-tech.com/shared-gpu"), GetExternalSharedResourceName(ManufacturerMetaX))

		assert.Equal(t, ResourceFamilyShared, ResourceFamilyOf("metax-tech.com/shared-gpu"))
		assert.Equal(t, ResourceFamilyShared, ResourceFamilyOf("metax-tech.com/gpu.shared"))
		assert.Equal(t, ResourceFamilyExclusive, ResourceFamilyOf("metax-tech.com/gpu"))
		assert.True(t, IsKnownAcceleratableResourceName("metax-tech.com/shared-gpu"))

		base, ok := BaseResourceOf("metax-tech.com/shared-gpu")
		assert.True(t, ok)
		assert.Equal(t, core.ResourceName("metax-tech.com/gpu"), base)

		mfr, ok := ManufacturerOfAcceleratableResource("metax-tech.com/shared-gpu")
		assert.True(t, ok)
		assert.Equal(t, ManufacturerMetaX, mfr)

		// Pattern A using standard <base>.shared keeps <base> as Exclusive.
		assert.Equal(t, ResourceFamilyExclusive, ResourceFamilyOf("nvidia.com/gpu"))
		assert.Equal(t, ResourceFamilyShared, ResourceFamilyOf("nvidia.com/gpu.shared"))
		assert.False(t, IsExternalSharedPatternB(ManufacturerNVIDIA))
	})

	t.Run("pattern B classifies base as shared while preserving sliced and partitioned suffixes", func(t *testing.T) {
		restore := ApplyExternalSharedConfigForTest(map[string]ExternalSharedConfig{
			ManufacturerNVIDIA: {
				Enabled:      true,
				ResourceName: "",
			},
			ManufacturerAscend: {
				Enabled:      true,
				ResourceName: "huawei.com/npu",
			},
		})
		defer restore()

		assert.True(t, IsExternalSharedEnabled(ManufacturerNVIDIA))
		assert.True(t, IsExternalSharedPatternB(ManufacturerNVIDIA))
		assert.Equal(t, core.ResourceName("nvidia.com/gpu"), GetExternalSharedResourceName(ManufacturerNVIDIA))

		assert.True(t, IsExternalSharedEnabled(ManufacturerAscend))
		assert.True(t, IsExternalSharedPatternB(ManufacturerAscend))
		assert.Equal(t, core.ResourceName("huawei.com/npu"), GetExternalSharedResourceName(ManufacturerAscend))

		assert.Equal(t, ResourceFamilyShared, ResourceFamilyOf("nvidia.com/gpu"))
		assert.Equal(t, ResourceFamilyShared, ResourceFamilyOf("nvidia.com/gpu.shared"))
		assert.Equal(t, ResourceFamilyShared, ResourceFamilyOf("huawei.com/npu"))
		assert.Equal(t, ResourceFamilyExclusive, ResourceFamilyOf("amd.com/gpu"))

		assert.Equal(t, ResourceFamilySliced, ResourceFamilyOf("nvidia.com/gpu.sliced"))
		assert.Equal(t, ResourceFamilySliced, ResourceFamilyOf("nvidia.com/gpu.sliced.units"))
		assert.Equal(t, ResourceFamilySliced, ResourceFamilyOf("nvidia.com/gpu.sliced.cores-percentage"))
		assert.Equal(t, ResourceFamilySliced, ResourceFamilyOf("nvidia.com/gpu.sliced.memory-percentage"))
		assert.Equal(t, ResourceFamilySliced, ResourceFamilyOf("nvidia.com/gpu.sliced.memory-mib"))
		assert.Equal(t, ResourceFamilyPartitioned, ResourceFamilyOf("nvidia.com/gpu.partitioned"))
		assert.Equal(t, ResourceFamilyPartitioned, ResourceFamilyOf("nvidia.com/gpu.partitioned.units"))
		assert.Equal(t, ResourceFamilyPartitioned, ResourceFamilyOf("nvidia.com/gpu.partitioned.mig-3g.40gb"))
		assert.True(t, IsKnownAcceleratableResourceName("nvidia.com/gpu"))

		base, ok := BaseResourceOf("nvidia.com/gpu")
		assert.True(t, ok)
		assert.Equal(t, core.ResourceName("nvidia.com/gpu"), base)

		mfr, ok := ManufacturerOfAcceleratableResource("nvidia.com/gpu")
		assert.True(t, ok)
		assert.Equal(t, ManufacturerNVIDIA, mfr)
	})

	// Confirm invalid qualified names are rejected rather than registered.
	t.Run("rejects malformed external shared resourceName values", func(t *testing.T) {
		for _, bad := range []core.ResourceName{
			"cpu",
			"nvidia.com/gpu/shared",
			"nvidia.com/",
			"/shared",
			"NVIDIA.com/gpu.shared",
			"nvidia.com/-gpu",
			"credits.gpustack.ai/nvidia",
			"device.gpustack.ai/nvidia.visibility",
			"nvidia.com/gpu.sliced.custom",
			"nvidia.com/gpu.partitioned.custom",
			"amd.com/gpu",
		} {
			reason, rejected := isReservedOrCollidingExternalSharedResource(
				ManufacturerNVIDIA, bad, map[core.ResourceName]string{},
			)
			assert.True(t, rejected, "expected %q to be rejected", bad)
			assert.NotEmpty(t, reason, "expected rejection reason for %q", bad)
		}
	})

	// Confirm restore cleaned up package state.
	assert.Equal(t, ResourceFamilyExclusive, ResourceFamilyOf("nvidia.com/gpu"))
	assert.Equal(t, ResourceFamilyNone, ResourceFamilyOf("metax-tech.com/shared-gpu"))
	assert.False(t, IsExternalSharedEnabled(ManufacturerNVIDIA))
}
