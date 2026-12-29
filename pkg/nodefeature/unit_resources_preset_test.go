package nodefeature

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/util/sets"
)

// presetLookupCases is the corpus driven through both the shipped table and an entry-shuffled
// copy of it, so every expectation below doubles as an order-independence assertion.
var presetLookupCases = []struct {
	name         string
	manufacturer string
	product      string
	cpu          string
	ram          string
}{
	// Every rung of the ladder is reachable. The flagship parts sit above their VRAM band
	// because every published host gives them 200GB or more per card.
	{"xlarge", "nvidia", "NVIDIA H100 80GB HBM3", "12", "192Gi"},
	{"xlarge, label-sanitized twin", "nvidia", "NVIDIA-H100-80GB-HBM3", "12", "192Gi"},
	{"large", "nvidia", "NVIDIA L40S", "12", "128Gi"},
	{"medium", "nvidia", "NVIDIA A10G", "8", "64Gi"},
	{"small", "nvidia", "Tesla T4", "8", "32Gi"},
	{"small, label-sanitized twin", "nvidia", "Tesla-T4", "8", "32Gi"},
	{"unified memory overrides the vram band", "nvidia", "NVIDIA GB10", "8", "32Gi"},

	// Real-world suffixes of one family all reach the same tier.
	{"pcie variant", "nvidia", "NVIDIA H100 PCIe", "12", "192Gi"},
	{"nvl variant", "nvidia", "NVIDIA H100 NVL", "12", "192Gi"},
	{"bare chip name", "nvidia", "H100", "12", "192Gi"},

	// The ordered `by` walk and its whole-token matching.
	{"sku split, 80gb wins", "nvidia", "NVIDIA A100 80GB PCIe", "12", "128Gi"},
	{"sku split, 40gb", "nvidia", "NVIDIA A100-SXM4-40GB", "8", "64Gi"},
	{"sku split, catch-all is the smaller sku", "nvidia", "NVIDIA A100", "8", "64Gi"},
	{"a whole token, not a substring", "nvidia", "NVIDIA A100 140GB", "8", "64Gi"},
	{"volta sku split, 16gb", "nvidia", "Tesla V100-SXM2-16GB", "8", "32Gi"},
	{"volta sku split, 32gb", "nvidia", "Tesla V100-SXM2-32GB", "8", "64Gi"},

	// Siblings whose names share a string prefix must never collapse into one entry.
	{"a10 is not a100", "nvidia", "NVIDIA A10", "8", "64Gi"},
	{"l4 is not l40", "nvidia", "NVIDIA L4", "8", "32Gi"},
	{"l40 is not l40s", "nvidia", "NVIDIA L40", "8", "64Gi"},
	{"a small ada part is not a100 or rtx-4090", "nvidia", "NVIDIA RTX 4000 Ada", "8", "32Gi"},
	{"v100s is not v100", "nvidia", "Tesla V100S-PCIE-32GB", "8", "32Gi"},
	{"z100l is not z100", "hygon", "Z100L", "8", "32Gi"},
	{"bw100 is not bw1000", "hygon", "BW100", "12", "128Gi"},
	{"bw1000 is not bw100", "hygon", "BW1000", "12", "192Gi"},
	{"310p is not a 910 part", "ascend", "310P3", "8", "64Gi"},

	// Leading marketing tokens are stripped, repeatedly where a name carries two.
	{"one marketing token", "nvidia", "NVIDIA GeForce RTX 4090", "8", "64Gi"},
	{"another marketing token", "nvidia", "Quadro RTX 6000", "8", "32Gi"},
	{"two marketing tokens", "amd", "AMD Radeon Instinct MI300X OAM", "12", "192Gi"},

	// Ascend reports the raw DCMI chip name, bare as often as prefixed, and never with a memory
	// token — so every chip suffix carries its own entry.
	{"ascend bare chip name", "ascend", "910B2", "8", "64Gi"},
	{"ascend prefixed chip name", "ascend", "Ascend910B2", "8", "64Gi"},
	{"ascend variant shares its parent's tier", "ascend", "910B4-1", "8", "64Gi"},
	{"ascend a3 name tokenizes in two", "ascend", "910_9391", "12", "192Gi"},
	// The detector maps these alias shapes onto a SoC only when it cannot recognize the name, so
	// their real form is unknown and no entry claims them. They must land on the fallback rather
	// than on the tier of the family the detector would have guessed.
	{"ascend 910b alias shape", "ascend", "A2G1", "4", "16Gi"},
	{"ascend 310p alias shape", "ascend", "I21", "4", "16Gi"},
	// The 950 generation is the one whose suffix rides in the same token as the number, so each
	// suffix needs its own entry and the bare number cannot stand in for them. The detector folds
	// every 950 name onto one family by prefix; this table does not, and the last case is what
	// that costs — a suffix listed nowhere here takes the fallback rather than its siblings' tier.
	{"ascend 950 bare", "ascend", "Ascend950", "12", "192Gi"},
	{"ascend 950 prefill part", "ascend", "Ascend950PR", "12", "192Gi"},
	{"ascend 950 decode part", "ascend", "Ascend950DT", "12", "192Gi"},
	{"ascend 950 part reported without the vendor prefix", "ascend", "950PR", "12", "192Gi"},
	{"an unlisted 950 suffix falls back", "ascend", "Ascend950XX", "4", "16Gi"},

	// Vendor-specific product shapes.
	{"underscore separates tokens", "hygon", "K100_AI", "12", "128Gi"},
	{"the hyphenated twin resolves alike", "hygon", "K100-AI", "12", "128Gi"},
	{"metax carries its own prefix", "metax", "MXC500", "8", "64Gi"},
	{"metax flagship", "metax", "MXC550", "12", "128Gi"},
	{"mthreads", "mthreads", "MTT S4000", "8", "64Gi"},
	{"mthreads successor", "mthreads", "MTT S5000", "8", "64Gi"},
	{"cambricon rich name", "cambricon", "MLU370-X4", "8", "64Gi"},
	{"cambricon enum name", "cambricon", "MLU370", "8", "64Gi"},
	{"cambricon later generation", "cambricon", "MLU590-M9", "8", "64Gi"},
	{"metax siblings do not share a tier", "metax", "MXC588", "12", "128Gi"},
	{"iluvatar", "iluvatar", "Iluvatar BI-V150", "8", "64Gi"},
	{"thead", "thead", "PPU-ZW810E", "8", "64Gi"},
	{"thead supernode part", "thead", "PPU-ZWM890", "8", "64Gi"},
	{"amd export sku", "amd", "AMD Instinct MI308X", "12", "192Gi"},
	{"intel gaudi2", "intel", "Intel Gaudi2", "8", "64Gi"},
	{"intel gaudi3", "intel", "Intel Gaudi3", "8", "64Gi"},
	{"intel max 1100", "intel", "Intel Data Center GPU Max 1100", "8", "64Gi"},
	{"intel max 1550", "intel", "Intel Data Center GPU Max 1550", "12", "128Gi"},
	{"intel max 1550 bare", "intel", "Max 1550", "12", "128Gi"},
	{"intel arc pro b60", "intel", "Intel Arc Pro B60 Graphics", "8", "64Gi"},
	{"intel arc pro b60 label-sanitized twin", "intel", "Intel-Arc-Pro-B60-Graphics", "8", "64Gi"},
	{"intel unlisted battlemage part falls back", "intel", "Intel Arc B580 Graphics", "4", "16Gi"},
	{"denglin ks38", "denglin", "Denglin KS38", "8", "64Gi"},
	{"denglin ks38 bare", "denglin", "KS38", "8", "64Gi"},
	{"denglin ks38 quad normalized", "denglin", "KS38 QUAD", "8", "64Gi"},
	{"denglin ks38 quad die 0", "denglin", "KS38 QUAD-0", "8", "64Gi"},
	{"denglin ks38 quad die 1", "denglin", "KS38 QUAD-1", "8", "64Gi"},
	{"biren br104 bare", "biren", "BR104", "8", "64Gi"},
	{"biren br104 prefixed", "biren", "Biren BR104", "8", "64Gi"},
	{"biren br100 bare", "biren", "BR100", "12", "128Gi"},
	{"biren br100 prefixed", "biren", "Biren BR100", "12", "128Gi"},
	{"biren unlisted product falls back", "biren", "BR200", "4", "16Gi"},
	{"enflame s60 bare", "enflame", "S60", "8", "64Gi"},
	{"enflame s60 prefixed", "enflame", "Enflame S60", "8", "64Gi"},
	{"enflame s60g bare", "enflame", "S60G", "8", "64Gi"},
	{"enflame t20 bare", "enflame", "T20", "8", "64Gi"},
	{"enflame i20 bare", "enflame", "I20", "8", "64Gi"},
	{"enflame unlisted product falls back", "enflame", "S90", "4", "16Gi"},
	{"kunlunxin p800 bare", "kunlunxin", "P800", "12", "128Gi"},
	{"kunlunxin p800 pcie", "kunlunxin", "P800 PCIe", "12", "128Gi"},
	{"kunlunxin p800 oam prefixed", "kunlunxin", "Kunlunxin P800 OAM", "12", "128Gi"},
	{"kunlunxin p800 pro", "kunlunxin", "P800 Pro", "12", "128Gi"},
	{"kunlunxin p900", "kunlunxin", "P900 OAM", "12", "128Gi"},
	{"kunlunxin r200", "kunlunxin", "R200", "8", "64Gi"},
	{"kunlunxin r300", "kunlunxin", "R300", "8", "64Gi"},
	{"kunlunxin unlisted product falls back", "kunlunxin", "R100", "4", "16Gi"},

	// Everything the table does not positively recognize keeps today's value.
	{"unknown product", "nvidia", "NVIDIA RTX 5070", "4", "16Gi"},
	{"the unknown-card sentinel", "cambricon", "MLU", "4", "16Gi"},
	// A brand written as two words defeats the manufacturer trim, and the entries are written
	// against what the detectors emit rather than against marketing names — so the branded forms
	// are deliberately uncovered. If one ever shows up on a real node, these are the cases that
	// say why, and adding a strip sequence is the fix.
	{"a multi-word brand is not the emitted name", "metax", "Meta X C500", "4", "16Gi"},
	{"another multi-word brand", "mthreads", "Moore Threads MTT S4000", "4", "16Gi"},
	{"a pci.ids composite name", "amd", "Navi 32 [Radeon RX 7700 XT / 7800 XT]", "4", "16Gi"},
	{"an undetectable manufacturer", "kunlun", "P800", "4", "16Gi"},
	{"empty product", "nvidia", "", "4", "16Gi"},
	{"product is the manufacturer alone", "nvidia", "NVIDIA", "4", "16Gi"},
	{"product is a lone stripped token", "nvidia", "Tesla", "4", "16Gi"},
	{"product normalizes to an empty key", "nvidia", "!!!", "4", "16Gi"},
}

func TestPresetUnitResources(t *testing.T) {
	for _, c := range presetLookupCases {
		t.Run(c.name, func(t *testing.T) {
			cpu, ram := PresetUnitResources(c.manufacturer, c.product)
			assert.Equal(t, c.cpu, cpu, "unit CPU")
			assert.Equal(t, c.ram, ram, "unit RAM")
		})
	}
}

// TestPresetUnitResourcesIgnoresEntryOrder drives the whole corpus against a table whose entries
// are reversed. Only the entry lists are permuted: a `by` list's order is deliberately semantic,
// and TestPresetUnitResourcesByOrderIsSemantic is what pins that half.
func TestPresetUnitResourcesIgnoresEntryOrder(t *testing.T) {
	shuffled := &unitResourcesPresets{
		Tiers:    _UnitResourcesPresetTable.Tiers,
		Strip:    slices.Clone(_UnitResourcesPresetTable.Strip),
		Families: make(map[string][]unitResourcesPresetEntry, len(_UnitResourcesPresetTable.Families)),
	}
	slices.Reverse(shuffled.Strip)
	for manufacturer, entries := range _UnitResourcesPresetTable.Families {
		reversed := slices.Clone(entries)
		slices.Reverse(reversed)
		shuffled.Families[manufacturer] = reversed
	}
	require.NoError(t, shuffled.validate(), "the permuted table must still be valid")

	for _, c := range presetLookupCases {
		t.Run(c.name, func(t *testing.T) {
			cpu, ram := shuffled.lookup(c.manufacturer, c.product)
			assert.Equal(t, c.cpu, cpu, "unit CPU")
			assert.Equal(t, c.ram, ram, "unit RAM")
		})
	}
}

// TestPresetUnitResourcesByOrderIsSemantic pins the one part of the table whose order does
// decide the outcome, so that reordering a `by` list is a visible behavior change rather than a
// silent one. Entry order cannot matter — at most one entry ever matches a key — but two `by`
// tokens of the same entry can both appear in one key, and the first listed wins. No product
// string a detector emits carries two capacity tokens, so the ambiguity is synthetic; the point
// of pinning it is that the declared order is the tie-break, rather than the tie-break being
// undefined.
func TestPresetUnitResourcesByOrderIsSemantic(t *testing.T) {
	const product = "NVIDIA A100 80GB 40GB"

	cases := []struct {
		name string
		by   string
		cpu  string
		ram  string
	}{
		{
			name: "the first listed token wins",
			by: "        - {token: 80gb, family: a100-80gb, tier: large}\n" +
				"        - {token: 40gb, family: a100-40gb, tier: medium}\n",
			cpu: "12",
			ram: "128Gi",
		},
		{
			name: "reversing the list reverses the outcome",
			by: "        - {token: 40gb, family: a100-40gb, tier: medium}\n" +
				"        - {token: 80gb, family: a100-80gb, tier: large}\n",
			cpu: "8",
			ram: "64Gi",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			fixture := presetFixture{
				families: "families:\n  nvidia:\n    - prefix: a100\n      family: a100\n" +
					"      tier: medium\n      by:\n" + c.by,
			}
			table, err := loadUnitResourcesPresets([]byte(fixture.yaml()))
			require.NoError(t, err)

			cpu, ram := table.lookup("nvidia", product)
			assert.Equal(t, c.cpu, cpu, "unit CPU")
			assert.Equal(t, c.ram, ram, "unit RAM")
		})
	}

	t.Run("the shipped table declares the larger capacity first", func(t *testing.T) {
		cpu, ram := PresetUnitResources("nvidia", product)
		assert.Equal(t, "12", cpu, "unit CPU")
		assert.Equal(t, "128Gi", ram, "unit RAM")
	})
}

// TestPresetUnitResourcesMatchesAtMostOneEntry is the property half of the one-product-one-tier
// guarantee: for keys built out of the table's own prefixes and plausible suffixes, no
// manufacturer ever has two entries matching the same key. It counts entries only — the variant
// list inside an entry resolves by declared order, which TestPresetUnitResourcesByOrderIsSemantic
// pins instead.
func TestPresetUnitResourcesMatchesAtMostOneEntry(t *testing.T) {
	suffixes := []string{"", "-x", "-80gb", "0", "-1-2", "-sxm4-40gb", "_ai"}

	for manufacturer, entries := range _UnitResourcesPresetTable.Families {
		for _, e := range entries {
			for _, suffix := range suffixes {
				key := e.Prefix + suffix
				var matched []string
				for _, candidate := range entries {
					if hasTokenPrefix(splitPresetTokens(key), splitPresetTokens(candidate.Prefix)) {
						matched = append(matched, candidate.Prefix)
					}
				}
				assert.LessOrEqualf(t, len(matched), 1,
					"key %q of %s matched %v", key, manufacturer, matched)
			}
		}
	}
}

// TestShippedUnitResourcesPresetTable pins the properties of the shipped table that are policy
// rather than structure, so a data edit that breaks them fails here rather than in the field.
func TestShippedUnitResourcesPresetTable(t *testing.T) {
	t.Run("every tier stays within the flat-CPU ceiling", func(t *testing.T) {
		// Above 48 GiB the ladder deliberately stops growing CPU, so that N single-card Pods
		// still fit a real N-card node when general-resource overcommit is turned off.
		for name, tier := range _UnitResourcesPresetTable.Tiers {
			cpu, err := parsePresetUnitCPU(tier.CPU)
			require.NoErrorf(t, err, "tier %s", name)
			assert.LessOrEqualf(t, cpu, int32(12), "tier %s CPU", name)
		}
	})

	t.Run("the fallback is today's value", func(t *testing.T) {
		cpu, ram := PresetUnitResources("nvidia", "a product no table will ever carry")
		assert.Equal(t, "4", cpu)
		assert.Equal(t, "16Gi", ram)
	})

	t.Run("the accepted manufacturer keys are the detectable ones", func(t *testing.T) {
		// The validator cannot read the registry knowns.go builds, since that init runs after
		// the table loads. This is the guard against the two drifting apart.
		assert.ElementsMatch(t,
			GetKnownAcceleratableManufacturers(),
			sets.List(_UnitResourcesPresetManufacturers))
	})
}

// presetFixture composes a preset table out of its three blocks, so a case states only the block
// it is exercising.
type presetFixture struct {
	tiers    string
	strip    string
	families string
}

const (
	validPresetTiers = `tiers:
  fallback: {cpu: "4", ram: 16Gi}
  small: {cpu: "8", ram: 32Gi}
  medium: {cpu: "8", ram: 64Gi}
  large: {cpu: "12", ram: 128Gi}
  xlarge: {cpu: "12", ram: 192Gi}
`
	validPresetStrip = `strip: [tesla]
`
	validPresetFamilies = `families:
  nvidia:
    - {prefix: h100, family: h100, tier: xlarge}
`
)

func (f presetFixture) yaml() string {
	tiers, strip, families := f.tiers, f.strip, f.families
	if tiers == "" {
		tiers = validPresetTiers
	}
	if strip == "" {
		strip = validPresetStrip
	}
	if families == "" {
		families = validPresetFamilies
	}
	return tiers + strip + families
}

// TestLoadUnitResourcesPresetsRejects drives one purpose-built bad table per validation rule.
func TestLoadUnitResourcesPresetsRejects(t *testing.T) {
	cases := []struct {
		name    string
		rule    string
		fixture presetFixture
		errMsg  string
	}{
		{
			name: "an undefined tier name",
			rule: "V1",
			fixture: presetFixture{
				families: "families:\n  nvidia:\n    - {prefix: h100, family: h100, tier: huge}\n",
			},
			errMsg: `"huge" is not a defined tier`,
		},
		{
			name: "an extra tier",
			rule: "V1",
			fixture: presetFixture{
				tiers: validPresetTiers + `  huge: {cpu: "16", ram: 256Gi}` + "\n",
			},
			errMsg: "must define exactly",
		},
		{
			name: "a missing tier",
			rule: "V1",
			fixture: presetFixture{
				tiers: `tiers:
  fallback: {cpu: "4", ram: 16Gi}
  small: {cpu: "8", ram: 32Gi}
  medium: {cpu: "8", ram: 64Gi}
  large: {cpu: "12", ram: 128Gi}
`,
			},
			errMsg: "must define exactly",
		},
		{
			name: "a mutated fallback, which would break the zero-regression promise",
			rule: "V1",
			fixture: presetFixture{
				tiers: `tiers:
  fallback: {cpu: "8", ram: 32Gi}
  small: {cpu: "8", ram: 32Gi}
  medium: {cpu: "8", ram: 64Gi}
  large: {cpu: "12", ram: 128Gi}
  xlarge: {cpu: "12", ram: 192Gi}
`,
			},
			errMsg: "must stay 4 CPU / 16Gi",
		},
		{
			// The count check passes, so this is caught by name rather than by arity, and the
			// error has to name the missing key instead of blaming the fallback's value.
			name: "the right number of tiers, but one of them renamed",
			rule: "V1",
			fixture: presetFixture{
				tiers: `tiers:
  baseline: {cpu: "4", ram: 16Gi}
  small: {cpu: "8", ram: 32Gi}
  medium: {cpu: "8", ram: 64Gi}
  large: {cpu: "12", ram: 128Gi}
  xlarge: {cpu: "12", ram: 192Gi}
`,
			},
			errMsg: `"fallback" is missing`,
		},
		{
			name: "a small tier that is not strictly above the fallback",
			rule: "V1",
			fixture: presetFixture{
				tiers: `tiers:
  fallback: {cpu: "4", ram: 16Gi}
  small: {cpu: "4", ram: 16Gi}
  medium: {cpu: "8", ram: 64Gi}
  large: {cpu: "12", ram: 128Gi}
  xlarge: {cpu: "12", ram: 192Gi}
`,
			},
			errMsg: "must be strictly larger",
		},
		{
			name: "a non-monotonic ladder",
			rule: "V1",
			fixture: presetFixture{
				tiers: `tiers:
  fallback: {cpu: "4", ram: 16Gi}
  small: {cpu: "8", ram: 32Gi}
  medium: {cpu: "8", ram: 64Gi}
  large: {cpu: "8", ram: 32Gi}
  xlarge: {cpu: "12", ram: 192Gi}
`,
			},
			errMsg: "must not be smaller",
		},
		{
			name: "a CPU that parses as int64 but overflows int32, which the webhook would reject",
			rule: "V1",
			fixture: presetFixture{
				tiers: `tiers:
  fallback: {cpu: "4", ram: 16Gi}
  small: {cpu: "8", ram: 32Gi}
  medium: {cpu: "8", ram: 64Gi}
  large: {cpu: "12", ram: 128Gi}
  xlarge: {cpu: "3000000000", ram: 192Gi}
`,
			},
			errMsg: "must be a positive integer with no unit suffix",
		},
		{
			name: "a RAM suffix in the wrong case, which the webhook would reject",
			rule: "V1",
			fixture: presetFixture{
				tiers: `tiers:
  fallback: {cpu: "4", ram: 16Gi}
  small: {cpu: "8", ram: 32Gi}
  medium: {cpu: "8", ram: 64Gi}
  large: {cpu: "12", ram: 128Gi}
  xlarge: {cpu: "12", ram: 192gi}
`,
			},
			errMsg: `must carry a case-sensitive "Gi" suffix`,
		},
		{
			name: "a misspelled manufacturer",
			rule: "V2",
			fixture: presetFixture{
				families: "families:\n  nvdiia:\n    - {prefix: h100, family: h100, tier: xlarge}\n",
			},
			errMsg: "is not a manufacturer the operator can detect",
		},
		{
			name: "a repeated prefix",
			rule: "V3",
			fixture: presetFixture{
				families: `families:
  nvidia:
    - {prefix: h100, family: h100, tier: xlarge}
    - {prefix: h100, family: h100-again, tier: large}
`,
			},
			errMsg: `prefix "h100" is used twice`,
		},
		{
			name: "a prefix that token-prefixes a sibling",
			rule: "V3",
			fixture: presetFixture{
				families: `families:
  nvidia:
    - {prefix: a100, family: a100, tier: medium}
    - {prefix: a100-sxm, family: a100-sxm, tier: large}
`,
			},
			errMsg: `is a token-prefix of "a100-sxm"`,
		},
		{
			name: "a family name claimed twice",
			rule: "V4",
			fixture: presetFixture{
				families: `families:
  nvidia:
    - {prefix: h100, family: hopper, tier: xlarge}
    - {prefix: h200, family: hopper, tier: xlarge}
`,
			},
			errMsg: "is already claimed elsewhere",
		},
		{
			name: "a family name a variant re-claims",
			rule: "V4",
			fixture: presetFixture{
				families: `families:
  nvidia:
    - prefix: a100
      family: a100
      tier: medium
      by:
        - {token: 80gb, family: a100, tier: large}
`,
			},
			errMsg: "is already claimed elsewhere",
		},
		{
			name: "an empty variant token",
			rule: "V5",
			fixture: presetFixture{
				families: `families:
  nvidia:
    - prefix: a100
      family: a100
      tier: medium
      by:
        - {token: "", family: a100-blank, tier: large}
`,
			},
			errMsg: "must not be empty",
		},
		{
			name: "a repeated variant token",
			rule: "V5",
			fixture: presetFixture{
				families: `families:
  nvidia:
    - prefix: a100
      family: a100
      tier: medium
      by:
        - {token: 80gb, family: a100-80gb, tier: large}
        - {token: 80gb, family: a100-80gb-again, tier: xlarge}
`,
			},
			errMsg: "is listed twice",
		},
		{
			name: "a variant token equal to a token of its own prefix",
			rule: "V5",
			fixture: presetFixture{
				families: `families:
  nvidia:
    - prefix: a100-sxm
      family: a100-sxm
      tier: medium
      by:
        - {token: sxm, family: a100-sxm-variant, tier: large}
`,
			},
			errMsg: "makes the entry's own tier unreachable",
		},
		{
			name: "an empty prefix, which would swallow the whole manufacturer",
			rule: "V6",
			fixture: presetFixture{
				families: "families:\n  nvidia:\n    - {prefix: \"\", family: anything, tier: xlarge}\n",
			},
			errMsg: "must carry at least one token",
		},
		{
			name: "a prefix carrying only separators",
			rule: "V6",
			fixture: presetFixture{
				families: "families:\n  nvidia:\n    - {prefix: \"-\", family: anything, tier: xlarge}\n",
			},
			errMsg: "must carry at least one token",
		},
		{
			name: "an uppercase prefix",
			rule: "V6",
			fixture: presetFixture{
				families: "families:\n  nvidia:\n    - {prefix: H100, family: h100, tier: xlarge}\n",
			},
			errMsg: "must be lowercase",
		},
		{
			name: "a variant token carrying a separator",
			rule: "V6",
			fixture: presetFixture{
				families: `families:
  nvidia:
    - prefix: a100
      family: a100
      tier: medium
      by:
        - {token: 80-gb, family: a100-80gb, tier: large}
`,
			},
			errMsg: "must be a single lowercase",
		},
		{
			name:    "an empty strip sequence",
			rule:    "V7",
			fixture: presetFixture{strip: "strip: [\"\"]\n"},
			errMsg:  "must carry at least one token",
		},
		{
			name:    "a repeated strip sequence",
			rule:    "V7",
			fixture: presetFixture{strip: "strip: [tesla, tesla]\n"},
			errMsg:  "is listed twice",
		},
		{
			name:    "a strip sequence that token-prefixes another",
			rule:    "V7",
			fixture: presetFixture{strip: "strip: [radeon, radeon-instinct]\n"},
			errMsg:  "depend on the order the two are listed in",
		},
		{
			name: "a prefix shadowed by the strip",
			rule: "V8",
			fixture: presetFixture{
				families: "families:\n  nvidia:\n    - {prefix: tesla-t4, family: t4, tier: small}\n",
			},
			errMsg: "starts with the stripped sequence",
		},
		{
			name: "a prefix shadowed by its own manufacturer name",
			rule: "V8",
			fixture: presetFixture{
				families: "families:\n  nvidia:\n    - {prefix: nvidia-h100, family: h100, tier: xlarge}\n",
			},
			errMsg: "starts with its own manufacturer name",
		},
		{
			name: "an unknown field",
			rule: "strict decode",
			fixture: presetFixture{
				families: "families:\n  nvidia:\n    - {prefix: h100, family: h100, tier: xlarge, require: [x]}\n",
			},
			errMsg: "decoding unit-resources presets",
		},
		{
			name: "a duplicate mapping key",
			rule: "strict decode",
			fixture: presetFixture{
				families: `families:
  nvidia:
    - {prefix: h100, family: h100, tier: xlarge}
  nvidia:
    - {prefix: a100, family: a100, tier: medium}
`,
			},
			errMsg: "decoding unit-resources presets",
		},
	}

	for _, c := range cases {
		t.Run(c.rule+": "+c.name, func(t *testing.T) {
			_, err := loadUnitResourcesPresets([]byte(c.fixture.yaml()))
			require.Error(t, err)
			assert.ErrorContains(t, err, c.errMsg)
		})
	}
}

// TestLoadUnitResourcesPresetsAccepts pins the tables the rules must NOT reject. A validation
// implemented on plain string prefixes instead of tokens would fail every case here, silently
// cutting a manufacturer's coverage down to whichever sibling was written first.
func TestLoadUnitResourcesPresetsAccepts(t *testing.T) {
	cases := []struct {
		name    string
		fixture presetFixture
	}{
		{
			name: "siblings whose names share a string prefix",
			fixture: presetFixture{
				families: `families:
  nvidia:
    - {prefix: h20, family: h20, tier: medium}
    - {prefix: h200, family: h200, tier: xlarge}
    - {prefix: a10, family: a10, tier: small}
    - {prefix: a100, family: a100, tier: medium}
    - {prefix: l4, family: l4, tier: medium}
    - {prefix: l40, family: l40, tier: medium}
    - {prefix: l40s, family: l40s, tier: large}
`,
			},
		},
		{
			name: "one prefix per manufacturer across several manufacturers",
			fixture: presetFixture{
				strip: "strip: [radeon, instinct, meta-x, moore-threads]\n",
				families: `families:
  nvidia:
    - {prefix: h100, family: h100, tier: xlarge}
  amd:
    - {prefix: mi300x, family: mi300x, tier: xlarge}
  metax:
    - {prefix: c500, family: c500, tier: large}
`,
			},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := loadUnitResourcesPresets([]byte(c.fixture.yaml()))
			require.NoError(t, err)
		})
	}
}

// TestPresetUnitResourcesNormalization pins the normalization behaviors the table's coverage
// depends on. Each drives a purpose-built table, because the shipped one covers only the seed
// families.
func TestPresetUnitResourcesNormalization(t *testing.T) {
	cases := []struct {
		name         string
		fixture      presetFixture
		manufacturer string
		product      string
		cpu          string
		ram          string
	}{
		{
			name: "two marketing sequences are stripped in successive passes",
			fixture: presetFixture{
				strip:    "strip: [radeon, instinct]\n",
				families: "families:\n  amd:\n    - {prefix: mi300x, family: mi300x, tier: xlarge}\n",
			},
			manufacturer: "amd",
			product:      "AMD Radeon Instinct MI300X OAM",
			cpu:          "12",
			ram:          "192Gi",
		},
		{
			name: "a multi-word brand survives the manufacturer trim and needs a strip sequence",
			fixture: presetFixture{
				strip:    "strip: [meta-x]\n",
				families: "families:\n  metax:\n    - {prefix: c500, family: c500, tier: large}\n",
			},
			manufacturer: "metax",
			product:      "Meta X C500",
			cpu:          "12",
			ram:          "128Gi",
		},
		{
			name: "an underscore separates tokens exactly like a hyphen",
			fixture: presetFixture{
				families: "families:\n  hygon:\n    - {prefix: k100, family: k100, tier: large}\n",
			},
			manufacturer: "hygon",
			product:      "K100_AI",
			cpu:          "12",
			ram:          "128Gi",
		},
		{
			name: "the hyphenated twin of the same product resolves identically",
			fixture: presetFixture{
				families: "families:\n  hygon:\n    - {prefix: k100, family: k100, tier: large}\n",
			},
			manufacturer: "hygon",
			product:      "K100-AI",
			cpu:          "12",
			ram:          "128Gi",
		},
		{
			name: "the manufacturer trim is not token-boundary aware",
			fixture: presetFixture{
				// "AMD64 Accelerator" normalizes to "64-accelerator": the trim fires the instant
				// the buffer spells the manufacturer, mid-token. The table must not assume
				// otherwise.
				families: "families:\n  amd:\n    - {prefix: \"64\", family: amd64, tier: small}\n",
			},
			manufacturer: "amd",
			product:      "AMD64 Accelerator",
			cpu:          "8",
			ram:          "32Gi",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			table, err := loadUnitResourcesPresets([]byte(c.fixture.yaml()))
			require.NoError(t, err)

			cpu, ram := table.lookup(c.manufacturer, c.product)
			assert.Equal(t, c.cpu, cpu, "unit CPU")
			assert.Equal(t, c.ram, ram, "unit RAM")
		})
	}
}

// presetFamilyCases is the corpus of accelerator names driven through
// ResolveAcceleratorFamily.
//
// The names are the ones a benchmark and a node publish: a bare part number, a product line name,
// a part number inside a longer product string, and a name that already is a family.
var presetFamilyCases = []struct {
	name   string
	raw    string
	family string
}{
	{"the bare part number", "mi325x", "amd-mi325x"},
	{"the product line name", "AMD Instinct MI325X", "amd-mi325x"},
	{"the family itself", "amd-mi325x", "amd-mi325x"},
	{"the part number in a product string", "NVIDIA H100-SXM5-80GB", "nvidia-h100"},
	{"the memory in the name", "NVIDIA H100 80GB HBM3", "nvidia-h100"},
	{"the board suffix", "h100-sxm", "nvidia-h100"},
	{"the capacity in the name", "A100-SXM4-80GB", "nvidia-a100-80gb"},
	{"the smaller capacity in the name", "A100-SXM4-40GB", "nvidia-a100-40gb"},
	{"leading words that name no vendor", "Example Accelerator MI325X", "amd-mi325x"},
	{"the blackwell part", "b200", "nvidia-b200"},
	{"the blackwell superchip", "gb200", "nvidia-gb200"},
	{"the hopper part", "h200", "nvidia-h200"},
	{"the instinct part", "mi355x", "amd-mi355x"},
	{"the instinct part before it", "mi300x", "amd-mi300x"},
	{"intel arc pro b60", "Intel Arc Pro B60 Graphics", "intel-arc-pro-b60"},
	{"intel max 1550 with marketing prefix", "Intel Data Center GPU Max 1550", "intel-max-1550"},
	{"intel gaudi3", "Intel Gaudi3", "intel-gaudi3"},
	{"biren br104 bare", "BR104", "biren-br104"},
	{"biren br100 prefixed", "Biren BR100", "biren-br100"},
	{"enflame s60 bare", "S60", "enflame-s60"},
	{"enflame s60g prefixed", "Enflame S60G", "enflame-s60g"},
	{"enflame t20 prefixed", "Enflame T20", "enflame-t20"},
	{"enflame i20 prefixed", "Enflame I20", "enflame-i20"},
	{"kunlunxin p800 bare", "P800", "kunlunxin-p800"},
	{"kunlunxin p800 prefixed", "Kunlunxin P800 PCIe", "kunlunxin-p800"},
	{"kunlunxin p900 prefixed", "Kunlunxin P900 OAM", "kunlunxin-p900"},
	{"kunlunxin r200 prefixed", "Kunlunxin R200", "kunlunxin-r200"},
	{"kunlunxin r300 prefixed", "Kunlunxin R300", "kunlunxin-r300"},
	{"an accelerator the table does not cover", "Example Accelerator", ""},
	{"an empty name", "", ""},
	{"a name the table does not cover", "RTX 5070", ""},
	// A bare "v100" names the NVIDIA part and the Iluvatar boards that end in it, so it names
	// neither of them. The vendor settles it, and then it resolves.
	{"a bare name two families answer to", "v100", ""},
	{"the same name with its vendor", "NVIDIA V100", "nvidia-v100"},
	{"the board of another vendor", "Iluvatar BI-V100", "iluvatar-bi-v100"},
	{"a vendor-led name does not fall through to another vendor's family", "NVIDIA BI-V100", ""},
}

// TestResolveAcceleratorFamily asserts the family a raw accelerator name resolves to.
func TestResolveAcceleratorFamily(t *testing.T) {
	for _, c := range presetFamilyCases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.family, ResolveAcceleratorFamily(c.raw), "family")
		})
	}
}

// TestPresetAcceleratorFamily asserts the family the table declares for a manufacturer and a
// product.
//
// It reads the same entries the unit lookup reads, so the two cannot drift apart.
func TestPresetAcceleratorFamily(t *testing.T) {
	cases := []struct {
		name         string
		manufacturer string
		product      string
		family       string
	}{
		{"the instinct part", "amd", "AMD Instinct MI325X", "amd-mi325x"},
		{"the bare part number", "amd", "mi325x", "amd-mi325x"},
		{"the hopper part", "nvidia", "NVIDIA H100 80GB HBM3", "nvidia-h100"},
		{"the capacity in the name", "nvidia", "NVIDIA A100 80GB PCIe", "nvidia-a100-80gb"},
		{"intel arc pro b60", "intel", "Intel Arc Pro B60 Graphics", "intel-arc-pro-b60"},
		{"intel max 1100", "intel", "Intel Data Center GPU Max 1100", "intel-max-1100"},
		{"intel max 1550", "intel", "Intel Data Center GPU Max 1550", "intel-max-1550"},
		{"intel gaudi2", "intel", "Intel Gaudi2", "intel-gaudi2"},
		{"intel gaudi3", "intel", "Intel Gaudi3", "intel-gaudi3"},
		{"biren br104", "biren", "BR104", "biren-br104"},
		{"biren br100", "biren", "Biren BR100", "biren-br100"},
		{"enflame s60", "enflame", "S60", "enflame-s60"},
		{"enflame s60g", "enflame", "Enflame S60G", "enflame-s60g"},
		{"enflame t20", "enflame", "T20", "enflame-t20"},
		{"enflame i20", "enflame", "I20", "enflame-i20"},
		{"kunlunxin p800", "kunlunxin", "P800 PCIe", "kunlunxin-p800"},
		{"kunlunxin p900", "kunlunxin", "P900 OAM", "kunlunxin-p900"},
		{"kunlunxin r200", "kunlunxin", "R200", "kunlunxin-r200"},
		{"kunlunxin r300", "kunlunxin", "R300", "kunlunxin-r300"},
		{"the product no entry matches", "nvidia", "NVIDIA RTX 5070", ""},
		{"a manufacturer the table does not cover", "kunlun", "P800", ""},
		{"an empty product", "nvidia", "", ""},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.family, PresetAcceleratorFamily(c.manufacturer, c.product), "family")
		})
	}
}

// TestResolveAcceleratorFamilyReadsEveryDeclaredFamily asserts every family the
// table declares is resolved by its own name.
//
// It is the property a catalog depends on: a family the table states is a name
// this operator can read back.
func TestResolveAcceleratorFamilyReadsEveryDeclaredFamily(t *testing.T) {
	for _, entries := range _UnitResourcesPresetTable.Families {
		for _, e := range entries {
			t.Run(e.Family, func(t *testing.T) {
				assert.Equal(t, e.Family, ResolveAcceleratorFamily(e.Family), "family")
			})
			for _, v := range e.By {
				t.Run(v.Family, func(t *testing.T) {
					assert.Equal(t, v.Family, ResolveAcceleratorFamily(v.Family), "family")
				})
			}
		}
	}
}
