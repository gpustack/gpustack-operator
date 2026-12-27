package worker

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clitesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	ctrlinterceptor "sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	ctrlreconcile "sigs.k8s.io/controller-runtime/pkg/reconcile"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/devicemanager/detector"
	"gpustack.ai/gpustack/pkg/deviceplugin"
	"gpustack.ai/gpustack/pkg/kubeclients/kubernetes/scheme"
	"gpustack.ai/gpustack/pkg/nodefeature"
	"gpustack.ai/gpustack/pkg/setting/settingtest"
	"gpustack.ai/gpustack/pkg/systemmeta"
	"gpustack.ai/gpustack/pkg/systemname"
	"gpustack.ai/gpustack/pkg/utils/json"
	"gpustack.ai/gpustack/pkg/worker/settings"
)

const ledgerD = int32(nodefeature.ResourceMaxUnits)

// testAcceleratorKey is the pool key of the group every fixture node builds — the
// "${manufacturer}-${group ID}" form the views scope themselves to. It matches the key the
// reconciler-level fixtures set on InstanceType.Spec.AcceleratorGroup, since a pool counts only its
// own group.
const testAcceleratorKey = nodefeature.ManufacturerNVIDIA + "-a10g"

// cardFree is a whole, untouched card (Remaining seeded at D).
func cardFree() workercore.AcceleratorAllocation {
	return workercore.AcceleratorAllocation{Mode: workercore.DeviceAllocationModeNone, Remaining: ledgerD}
}

// cardExclusive is a card wholly taken for exclusive use (no Remaining).
func cardExclusive() workercore.AcceleratorAllocation {
	return workercore.AcceleratorAllocation{Mode: workercore.DeviceAllocationModeExclusive, Remaining: 0}
}

// cardShared keeps `slots` of the SharedResourceMaxSize ownership shares free.
func cardShared(slots int32) workercore.AcceleratorAllocation {
	unit := ledgerD / int32(nodefeature.SharedResourceMaxSize)
	return workercore.AcceleratorAllocation{Mode: workercore.DeviceAllocationModeShared, Remaining: slots * unit}
}

// cardSliced keeps `pct` of the 100 VRAM-percent units free.
func cardSliced(pct int32) workercore.AcceleratorAllocation {
	unit := ledgerD / 100
	return workercore.AcceleratorAllocation{Mode: workercore.DeviceAllocationModeSliced, Remaining: pct * unit}
}

func repeatCard(n int, c workercore.AcceleratorAllocation) []workercore.AcceleratorAllocation {
	out := make([]workercore.AcceleratorAllocation, n)
	for i := range out {
		out[i] = c
	}
	return out
}

func concatCards(groups ...[]workercore.AcceleratorAllocation) []workercore.AcceleratorAllocation {
	var out []workercore.AcceleratorAllocation
	for _, g := range groups {
		out = append(out, g...)
	}
	return out
}

// nodeDevices builds a single-node Devices object whose status ledger holds cards. It carries no
// capability side: a test that exercises the capability-gated views wants
// nodeDevicesWithCapability instead.
func nodeDevices(name string, labels map[string]string, cards ...workercore.AcceleratorAllocation) workercore.Devices {
	return workercore.Devices{
		ObjectMeta: meta.ObjectMeta{Name: name, Labels: labels},
		Spec: workercore.DevicesSpec{
			Groups: []workercore.DevicesGroup{{
				ID:           "a10g",
				Manufacturer: nodefeature.ManufacturerNVIDIA,
			}},
		},
		Status: workercore.DevicesStatus{
			Groups: []workercore.DevicesAllocationGroup{{
				ID:           "a10g",
				Manufacturer: nodefeature.ManufacturerNVIDIA,
				Accelerators: cards,
			}},
		},
	}
}

// profileCount is shorthand for one entry of a card's per-profile partition ledger.
func profileCount(name string, count int32) workercore.AcceleratorProfileCount {
	return workercore.AcceleratorProfileCount{Name: name, Count: count}
}

// cardPartitionedLedger is the ledger entry of a card in a hardware partitioning mode. Its
// scalar Remaining stays a whole card — the scalar ledger does not model partitions, which is
// exactly why an unscoped whole-card view would count it as free — and the per-profile
// remaining counts carry the real availability.
func cardPartitionedLedger(profiles ...workercore.AcceleratorProfileCount) workercore.AcceleratorAllocation {
	return workercore.AcceleratorAllocation{
		Mode:              workercore.DeviceAllocationModePartitioned,
		Remaining:         ledgerD,
		RemainingProfiles: profiles,
	}
}

// nodeCard pairs one card's reported capability (Devices.spec side) with its ledger entry
// (Devices.status side).
type nodeCard struct {
	capability workercore.AcceleratorStatus
	alloc      workercore.AcceleratorAllocation
}

// unpartitionedCard is a card offering logical slicing only.
func unpartitionedCard(alloc workercore.AcceleratorAllocation) nodeCard {
	return nodeCard{
		capability: workercore.AcceleratorStatus{
			LogicalSliced: workercore.AcceleratorLogicalSliced{Count: 10},
		},
		alloc: alloc,
	}
}

// unpartitionedCards wraps a ledger-only card list as logically sliceable cards, for the view
// tests: the logical-slice views are derived only for cards whose capability admits a slice, so
// a ledger alone does not describe a sliceable pool.
func unpartitionedCards(allocs ...workercore.AcceleratorAllocation) []nodeCard {
	out := make([]nodeCard, len(allocs))
	for i := range allocs {
		out[i] = unpartitionedCard(allocs[i])
	}
	return out
}

// wholeCardOnlyCard is a card reporting NEITHER slicing capability — an AMD card, or an Ascend
// outside the families that support software slicing. It serves whole-card claims and nothing
// else.
func wholeCardOnlyCard(alloc workercore.AcceleratorAllocation) nodeCard {
	return nodeCard{capability: workercore.AcceleratorStatus{}, alloc: alloc}
}

// partitionedCard is a card in a hardware partitioning mode: ceiling is its physical-slice
// ceiling (the largest instance count across its profiles), profiles its remaining ledger.
func partitionedCard(ceiling int32, profiles ...workercore.AcceleratorProfileCount) nodeCard {
	return nodeCard{
		capability: workercore.AcceleratorStatus{
			PhysicalSliced: workercore.AcceleratorPhysicalSliced{Count: ceiling},
		},
		alloc: cardPartitionedLedger(profiles...),
	}
}

// catalogProfile is one entry of a card's physical-slice capability catalog: a profile name and
// the instances an otherwise empty card could build of it.
func catalogProfile(name string, count int32) workercore.AcceleratorPhysicalSlicedProfile {
	return workercore.AcceleratorPhysicalSlicedProfile{Name: name, Count: count}
}

// h100Catalog is the physical-slice catalog of an H100 80GB in MIG mode, in the order the detector
// reports it (not sorted by name, so a test asserting a sorted result actually pins the ordering).
// The six profiles compete for the same memory slices, so their counts are alternatives, not a sum.
var h100Catalog = []workercore.AcceleratorPhysicalSlicedProfile{
	catalogProfile("1g.10gb", 7),
	catalogProfile("2g.20gb", 3),
	catalogProfile("3g.40gb", 2),
	catalogProfile("4g.40gb", 1),
	catalogProfile("7g.80gb", 1),
	catalogProfile("1g.20gb", 4),
}

// cardPartitionedLedgerWithAllocated is cardPartitionedLedger plus the instances the card already
// holds, for the cases that exercise the pool's per-profile ledger.
func cardPartitionedLedgerWithAllocated(
	allocated, remaining []workercore.AcceleratorProfileCount,
) workercore.AcceleratorAllocation {
	alloc := cardPartitionedLedger(remaining...)
	alloc.AllocatedProfiles = allocated
	return alloc
}

// catalogPartitionedCard is a partitioned card carrying both sides the per-profile pool ledger
// joins: the capability catalog of every profile it offers (spec side) and its runtime ledger
// (status side). The ceiling is derived from the catalog, as the detector derives it.
func catalogPartitionedCard(
	catalog []workercore.AcceleratorPhysicalSlicedProfile, alloc workercore.AcceleratorAllocation,
) nodeCard {
	var ceiling int32
	for i := range catalog {
		ceiling = max(ceiling, catalog[i].Count)
	}
	return nodeCard{
		capability: workercore.AcceleratorStatus{
			PhysicalSliced: workercore.AcceleratorPhysicalSliced{Count: ceiling, Profiles: catalog},
		},
		alloc: alloc,
	}
}

// nodeDevicesWithCapability builds a single-node Devices carrying both sides the views join:
// the capability in spec.groups[].accelerators[].status and the ledger in
// status.groups[].accelerators[], paired by card ID.
func nodeDevicesWithCapability(name string, cards ...nodeCard) workercore.Devices {
	specCards := make([]workercore.Accelerator, len(cards))
	ledgerCards := make([]workercore.AcceleratorAllocation, len(cards))
	for i, c := range cards {
		id := fmt.Sprintf("card-%d", i)
		specCards[i] = workercore.Accelerator{ID: id, Index: uint32(i), Status: c.capability}
		ledgerCards[i] = c.alloc
		ledgerCards[i].ID = id
		ledgerCards[i].Index = uint32(i)
	}
	dev := nodeDevices(name, nil, ledgerCards...)
	dev.Spec = workercore.DevicesSpec{
		Groups: []workercore.DevicesGroup{{
			ID:           "a10g",
			Manufacturer: nodefeature.ManufacturerNVIDIA,
			Accelerators: specCards,
		}},
	}
	return dev
}

func wantView(t *testing.T, v workercore.InstanceTypeResource, orm, rem, capacity int64, label string) {
	t.Helper()
	assert.Equalf(t, orm, v.OnceMaxRequest.Value(), "%s OnceMaxRequest", label)
	assert.Equalf(t, rem, v.Remaining.Value(), "%s Remaining", label)
	assert.Equalf(t, capacity, v.Capacity.Value(), "%s Capacity", label)
}

// TestAcceleratorFourViews is the end-to-end acceptance oracle: the five-step
// pooling sequence on an 8× A10G node must reproduce the four-view progression
// exactly. On a single node OnceMaxRequest == Remaining for the exclusive view; the shared
// OnceMaxRequest counts the node's cards that still have a free ownership share, since a
// shared request names that many distinct cards; the sliced OnceMaxRequest is per-card (the
// freest card's percent), so it stays 100 while any card is free. Capacity stays the whole pool (8 / ×10 / ×100) throughout.
// No card here is in a partitioning mode, so the partitioned view stays zero at every
// step — the two populations are disjoint, and this pool has nothing in the second one.
func TestAcceleratorFourViews(t *testing.T) {
	cases := []struct {
		name                 string
		cards                []workercore.AcceleratorAllocation
		excl, shared, sliced int64
		// sharedCards is the shared OnceMaxRequest: the cards with at least one free share.
		sharedCards int64
	}{
		{
			name:  "init: 8 free",
			cards: repeatCard(8, cardFree()),
			excl:  8, shared: 80, sliced: 800, sharedCards: 8,
		},
		{
			name:  "step 1: 2 exclusive, 6 free",
			cards: concatCards(repeatCard(2, cardExclusive()), repeatCard(6, cardFree())),
			excl:  6, shared: 60, sliced: 600, sharedCards: 6,
		},
		{
			name:  "step 2: 2 exclusive, 2 shared (9 free each), 4 free",
			cards: concatCards(repeatCard(2, cardExclusive()), repeatCard(2, cardShared(9)), repeatCard(4, cardFree())),
			excl:  4, shared: 58, sliced: 400, sharedCards: 6,
		},
		{
			name:  "step 3: +2 sliced (80% free each), 2 free",
			cards: concatCards(repeatCard(2, cardExclusive()), repeatCard(2, cardShared(9)), repeatCard(2, cardSliced(80)), repeatCard(2, cardFree())),
			excl:  2, shared: 38, sliced: 360, sharedCards: 4,
		},
		{
			name:  "step 4: the two sliced cards drop to 78% free",
			cards: concatCards(repeatCard(2, cardExclusive()), repeatCard(2, cardShared(9)), repeatCard(2, cardSliced(78)), repeatCard(2, cardFree())),
			excl:  2, shared: 38, sliced: 356, sharedCards: 4,
		},
		{
			name:  "step 5: +1 exclusive, 1 free",
			cards: concatCards(repeatCard(3, cardExclusive()), repeatCard(2, cardShared(9)), repeatCard(2, cardSliced(78)), repeatCard(1, cardFree())),
			excl:  1, shared: 28, sliced: 256, sharedCards: 3,
		},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			devices := []workercore.Devices{nodeDevicesWithCapability("node-a", unpartitionedCards(c.cards...)...)}
			excl, shared, sliced, partitioned := getAcceleratorResources(devices, testAcceleratorKey)
			wantView(t, excl, c.excl, c.excl, 8, "exclusive")
			wantView(t, shared, c.sharedCards, c.shared, 80, "shared")
			// Every step above leaves at least one free card, so the freest-card sliced OnceMaxRequest is 100.
			wantView(t, sliced, 100, c.sliced, 800, "sliced")
			wantView(t, partitioned.InstanceTypeResource, 0, 0, 0, "partitioned")
		})
	}
}

// TestAcceleratorFourViews_MultiNode pins the per-node rollup: Remaining sums across nodes;
// exclusive/shared OnceMaxRequest is the largest single node (one allocation can span a node's
// cards, and never another node's), while sliced OnceMaxRequest is per-card (the freest card — 100
// here, all free).
func TestAcceleratorFourViews_MultiNode(t *testing.T) {
	devices := []workercore.Devices{
		nodeDevicesWithCapability("a", unpartitionedCards(repeatCard(4, cardFree())...)...),
		nodeDevicesWithCapability("b", unpartitionedCards(repeatCard(2, cardFree())...)...),
	}
	excl, shared, sliced, _ := getAcceleratorResources(devices, testAcceleratorKey)
	wantView(t, excl, 4, 6, 6, "exclusive")
	wantView(t, shared, 4, 60, 60, "shared")
	wantView(t, sliced, 100, 600, 600, "sliced")
}

// TestAcceleratorFourViews_SlicedOnceMaxIsPerCard pins that the sliced OnceMaxRequest is the
// freest single card's percent — not a node's card-sum. With no free card it is the largest
// per-card remainder (40 here, not 40+30+20), while Remaining still sums the whole pool.
func TestAcceleratorFourViews_SlicedOnceMaxIsPerCard(t *testing.T) {
	devices := []workercore.Devices{
		nodeDevicesWithCapability("a", unpartitionedCards(cardSliced(40), cardSliced(30), cardSliced(20))...),
	}
	_, _, sliced, _ := getAcceleratorResources(devices, testAcceleratorKey)
	wantView(t, sliced, 40, 90, 300, "sliced")
}

// TestAcceleratorFourViews_SharedOnceMaxCountsCards pins that the shared OnceMaxRequest is a card
// count, not a share count. A shared request names distinct cards, one ownership share on each, so
// a card with nine free shares still serves one card of it and a card with none serves nothing,
// while Remaining keeps counting the shares themselves.
func TestAcceleratorFourViews_SharedOnceMaxCountsCards(t *testing.T) {
	devices := []workercore.Devices{
		nodeDevicesWithCapability("a", unpartitionedCards(cardShared(9), cardShared(0), cardFree())...),
	}
	_, shared, _, _ := getAcceleratorResources(devices, testAcceleratorKey)
	wantView(t, shared, 2, 19, 30, "shared")
}

// TestAcceleratorFourViews_NeitherFamilyCard pins that a card reporting NEITHER slicing
// capability contributes to the whole-card views only. Not being partitioned does not make a card
// logically sliceable — an AMD card reports no slicing at all, and an Ascend reports it only for
// the families that support it. The device plugin, the node capacity and the AdmissionCheck all
// gate on the same predicate, so a logical-slice view derived from mere non-partitionedness would
// advertise a slice no layer below can place.
func TestAcceleratorFourViews_NeitherFamilyCard(t *testing.T) {
	devices := []workercore.Devices{nodeDevicesWithCapability("a",
		wholeCardOnlyCard(cardFree()),
		wholeCardOnlyCard(cardFree()),
		unpartitionedCard(cardFree()),
	)}
	excl, shared, sliced, partitioned := getAcceleratorResources(devices, testAcceleratorKey)
	wantView(t, excl, 3, 3, 3, "exclusive")
	wantView(t, shared, 3, 30, 30, "shared")
	// Only the one logically sliceable card backs the sliced view — capacity included.
	wantView(t, sliced, 100, 100, 100, "sliced")
	wantView(t, partitioned.InstanceTypeResource, 0, 0, 0, "partitioned")
}

// TestAcceleratorFourViews_Empty pins that a pool with no Devices yields zeroed views
// rather than panicking.
func TestAcceleratorFourViews_Empty(t *testing.T) {
	excl, shared, sliced, partitioned := getAcceleratorResources(nil, testAcceleratorKey)
	wantView(t, excl, 0, 0, 0, "exclusive")
	wantView(t, shared, 0, 0, 0, "shared")
	wantView(t, sliced, 0, 0, 0, "sliced")
	wantView(t, partitioned.InstanceTypeResource, 0, 0, 0, "partitioned")
}

// TestAcceleratorViews_LogicalOnlyPool pins that a pool of unpartitioned cards keeps the
// whole-card and logical-slice views it always reported, and reports no partition capacity.
func TestAcceleratorViews_LogicalOnlyPool(t *testing.T) {
	devices := []workercore.Devices{
		nodeDevicesWithCapability("a",
			unpartitionedCard(cardFree()),
			unpartitionedCard(cardSliced(80)),
		),
	}
	excl, shared, sliced, partitioned := getAcceleratorResources(devices, testAcceleratorKey)
	wantView(t, excl, 1, 1, 2, "exclusive")
	wantView(t, shared, 1, 10, 20, "shared")
	wantView(t, sliced, 100, 180, 200, "sliced")
	wantView(t, partitioned.InstanceTypeResource, 0, 0, 0, "partitioned")
}

// TestAcceleratorViews_PartitionOnlyPool pins that a pool whose cards are all in a hardware
// partitioning mode serves no whole-card or logical-slice claim — the scalar ledger of an empty
// partitioned card still reads a whole card, so an unscoped view would advertise capacity that
// cannot be admitted.
func TestAcceleratorViews_PartitionOnlyPool(t *testing.T) {
	devices := []workercore.Devices{
		nodeDevicesWithCapability("a",
			partitionedCard(7, profileCount("1g.5gb", 7), profileCount("2g.10gb", 3), profileCount("3g.20gb", 2)),
			partitionedCard(7, profileCount("1g.5gb", 7), profileCount("2g.10gb", 3), profileCount("3g.20gb", 2)),
		),
	}
	excl, shared, sliced, partitioned := getAcceleratorResources(devices, testAcceleratorKey)
	wantView(t, excl, 0, 0, 0, "exclusive")
	wantView(t, shared, 0, 0, 0, "shared")
	wantView(t, sliced, 0, 0, 0, "sliced")
	wantView(t, partitioned.InstanceTypeResource, 1, 14, 14, "partitioned")
}

// TestAcceleratorViews_MixedPool pins that every card contributes to exactly one side: the
// unpartitioned card alone backs the whole-card and logical-slice views, the partitioned card
// alone backs the partition view.
func TestAcceleratorViews_MixedPool(t *testing.T) {
	devices := []workercore.Devices{
		nodeDevicesWithCapability("a",
			unpartitionedCard(cardFree()),
			partitionedCard(7, profileCount("1g.5gb", 7), profileCount("2g.10gb", 3)),
		),
	}
	excl, shared, sliced, partitioned := getAcceleratorResources(devices, testAcceleratorKey)
	wantView(t, excl, 1, 1, 1, "exclusive")
	wantView(t, shared, 1, 10, 10, "shared")
	wantView(t, sliced, 100, 100, 100, "sliced")
	wantView(t, partitioned.InstanceTypeResource, 1, 7, 7, "partitioned")
}

// TestAcceleratorViews_PartitionSurvivesFirstAllocation pins that a card holding one small
// partition still advertises the further instances it can host — the view must not collapse to
// zero on the first allocation.
func TestAcceleratorViews_PartitionSurvivesFirstAllocation(t *testing.T) {
	devices := []workercore.Devices{
		nodeDevicesWithCapability("a",
			partitionedCard(7, profileCount("1g.5gb", 6), profileCount("2g.10gb", 2), profileCount("3g.20gb", 1)),
		),
	}
	_, _, _, partitioned := getAcceleratorResources(devices, testAcceleratorKey)
	wantView(t, partitioned.InstanceTypeResource, 1, 6, 7, "partitioned")
}

// TestAcceleratorViews_PartitionOnceMaxIsCappedAtOne pins that the partition OnceMaxRequest is a
// yes/no, not a count: 1 while any card can still host an instance and 0 when none can, however much
// the pool has left in total. Both ingress paths validate a partition request to be exactly one
// instance on exactly one card, so reporting the freest card's count — 5 here — would advertise a
// request they reject. Remaining still sums the whole pool.
func TestAcceleratorViews_PartitionOnceMaxIsCappedAtOne(t *testing.T) {
	devices := []workercore.Devices{
		nodeDevicesWithCapability("a",
			partitionedCard(7, profileCount("1g.5gb", 4)),
			partitionedCard(7, profileCount("1g.5gb", 2)),
		),
		nodeDevicesWithCapability("b",
			partitionedCard(7, profileCount("1g.5gb", 5)),
		),
	}
	_, _, _, partitioned := getAcceleratorResources(devices, testAcceleratorKey)
	wantView(t, partitioned.InstanceTypeResource, 1, 11, 21, "partitioned")

	// Every card full: no instance is placeable anywhere, so there is no single request to serve.
	full := []workercore.Devices{
		nodeDevicesWithCapability("a",
			partitionedCard(7, profileCount("1g.5gb", 0)),
			partitionedCard(7, profileCount("1g.5gb", 0)),
		),
	}
	_, _, _, partitioned = getAcceleratorResources(full, testAcceleratorKey)
	wantView(t, partitioned.InstanceTypeResource, 0, 0, 14, "partitioned")
}

// TestAcceleratorViews_PartitionProfileLedger pins the pool's per-profile partition ledger — the
// only pool-level answer to "which partition profiles can I still get". Neither of the
// alternatives answers it: the scalar Remaining is a best case over profiles that compete for the
// same hardware, and Detail.SlicedDetail is the static catalog, which does not move as instances
// are carved.
func TestAcceleratorViews_PartitionProfileLedger(t *testing.T) {
	cases := []struct {
		name  string
		cards []nodeCard

		wantORM, wantRem, wantCap int64
		wantAllocated             []workercore.AcceleratorProfileCount
		wantRemaining             []workercore.AcceleratorProfileCount
	}{
		{
			name:    "empty card offers every profile at its ceiling",
			wantORM: 1, wantRem: 7, wantCap: 7,
			cards: []nodeCard{catalogPartitionedCard(h100Catalog, cardPartitionedLedger(
				profileCount("1g.10gb", 7), profileCount("1g.20gb", 4), profileCount("2g.20gb", 3),
				profileCount("3g.40gb", 2), profileCount("4g.40gb", 1), profileCount("7g.80gb", 1),
			))},
			wantRemaining: []workercore.AcceleratorProfileCount{
				profileCount("1g.10gb", 7), profileCount("1g.20gb", 4), profileCount("2g.20gb", 3),
				profileCount("3g.40gb", 2), profileCount("4g.40gb", 1), profileCount("7g.80gb", 1),
			},
		},
		{
			// The card holds one 1g.10gb, which leaves 4g.40gb and 7g.80gb unbuildable: the ledger
			// drops them entirely, and the pool view must report them as zero rather than omit
			// them, so a reader can tell "offered but currently full" from "not offered at all".
			name:    "one carved instance squeezes the largest profiles to zero",
			wantORM: 1, wantRem: 6, wantCap: 7,
			cards: []nodeCard{catalogPartitionedCard(h100Catalog, cardPartitionedLedgerWithAllocated(
				[]workercore.AcceleratorProfileCount{profileCount("1g.10gb", 1)},
				[]workercore.AcceleratorProfileCount{
					profileCount("1g.10gb", 6), profileCount("1g.20gb", 3),
					profileCount("2g.20gb", 2), profileCount("3g.40gb", 1),
				},
			))},
			wantAllocated: []workercore.AcceleratorProfileCount{profileCount("1g.10gb", 1)},
			wantRemaining: []workercore.AcceleratorProfileCount{
				profileCount("1g.10gb", 6), profileCount("1g.20gb", 3), profileCount("2g.20gb", 2),
				profileCount("3g.40gb", 1), profileCount("4g.40gb", 0), profileCount("7g.80gb", 0),
			},
		},
		{
			// An older device manager recorded no placement geometry, so the card publishes no
			// ledger at all. Falling back to the catalog over-states an occupied card and converges
			// as soon as the ledger reports, whereas reporting zero would strand a working node.
			name:    "card without a ledger falls back to the catalog ceilings",
			wantORM: 1, wantRem: 7, wantCap: 7,
			cards: []nodeCard{catalogPartitionedCard(h100Catalog, cardPartitionedLedger())},
			wantRemaining: []workercore.AcceleratorProfileCount{
				profileCount("1g.10gb", 7), profileCount("1g.20gb", 4), profileCount("2g.20gb", 3),
				profileCount("3g.40gb", 2), profileCount("4g.40gb", 1), profileCount("7g.80gb", 1),
			},
		},
		{
			name:    "two cards sum per profile",
			wantORM: 1, wantRem: 13, wantCap: 14,
			cards: []nodeCard{
				catalogPartitionedCard(h100Catalog, cardPartitionedLedgerWithAllocated(
					[]workercore.AcceleratorProfileCount{profileCount("1g.10gb", 1)},
					[]workercore.AcceleratorProfileCount{
						profileCount("1g.10gb", 6), profileCount("1g.20gb", 3),
						profileCount("2g.20gb", 2), profileCount("3g.40gb", 1),
					},
				)),
				catalogPartitionedCard(h100Catalog, cardPartitionedLedger(
					profileCount("1g.10gb", 7), profileCount("1g.20gb", 4), profileCount("2g.20gb", 3),
					profileCount("3g.40gb", 2), profileCount("4g.40gb", 1), profileCount("7g.80gb", 1),
				)),
			},
			wantAllocated: []workercore.AcceleratorProfileCount{profileCount("1g.10gb", 1)},
			wantRemaining: []workercore.AcceleratorProfileCount{
				profileCount("1g.10gb", 13), profileCount("1g.20gb", 7), profileCount("2g.20gb", 5),
				profileCount("3g.40gb", 3), profileCount("4g.40gb", 1), profileCount("7g.80gb", 1),
			},
		},
		{
			name:    "unpartitioned cards contribute nothing",
			wantORM: 1, wantRem: 6, wantCap: 7,
			cards: []nodeCard{
				unpartitionedCard(cardFree()),
				wholeCardOnlyCard(cardFree()),
				catalogPartitionedCard(h100Catalog, cardPartitionedLedgerWithAllocated(
					[]workercore.AcceleratorProfileCount{profileCount("1g.10gb", 1)},
					[]workercore.AcceleratorProfileCount{
						profileCount("1g.10gb", 6), profileCount("1g.20gb", 3),
						profileCount("2g.20gb", 2), profileCount("3g.40gb", 1),
					},
				)),
			},
			wantAllocated: []workercore.AcceleratorProfileCount{profileCount("1g.10gb", 1)},
			wantRemaining: []workercore.AcceleratorProfileCount{
				profileCount("1g.10gb", 6), profileCount("1g.20gb", 3), profileCount("2g.20gb", 2),
				profileCount("3g.40gb", 1), profileCount("4g.40gb", 0), profileCount("7g.80gb", 0),
			},
		},
		{
			// A card carved to the point where no profile fits any more. Every offered profile
			// reads zero and the scalar OnceMaxRequest drops to 0 — the pool can host nothing,
			// so there is no single request it can serve.
			name:    "fully carved card offers nothing",
			wantORM: 0, wantRem: 0, wantCap: 7,
			cards: []nodeCard{catalogPartitionedCard(h100Catalog, cardPartitionedLedgerWithAllocated(
				[]workercore.AcceleratorProfileCount{profileCount("1g.10gb", 7)}, nil,
			))},
			wantAllocated: []workercore.AcceleratorProfileCount{profileCount("1g.10gb", 7)},
			wantRemaining: []workercore.AcceleratorProfileCount{
				profileCount("1g.10gb", 0), profileCount("1g.20gb", 0), profileCount("2g.20gb", 0),
				profileCount("3g.40gb", 0), profileCount("4g.40gb", 0), profileCount("7g.80gb", 0),
			},
		},
		{
			name:  "pool with no partitioned card reports no ledger",
			cards: []nodeCard{unpartitionedCard(cardFree()), unpartitionedCard(cardSliced(80))},
		},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			devices := []workercore.Devices{nodeDevicesWithCapability("node-a", c.cards...)}
			_, _, _, partitioned := getAcceleratorResources(devices, testAcceleratorKey)
			// The scalar view is asserted alongside the lists: both derive from the same ledger, so
			// a fallback that reached one and not the other would contradict itself.
			wantView(t, partitioned.InstanceTypeResource, c.wantORM, c.wantRem, c.wantCap, "partitioned")
			assert.Equal(t, c.wantAllocated, partitioned.AllocatedProfiles, "allocatedProfiles")
			assert.Equal(t, c.wantRemaining, partitioned.RemainingProfiles, "remainingProfiles")
		})
	}
}

// TestAcceleratorViews_PartitionCardMissingFromLedger pins that a partitioned card the detector has
// reported but whose status row the device plugin has not rebuilt yet still counts, falling back to
// its capability ceilings — the same treatment the node's per-profile capacity keys give it.
// Enumerating the partition views from the status side would drop the card entirely and report a
// working two-card node as a one-card one.
func TestAcceleratorViews_PartitionCardMissingFromLedger(t *testing.T) {
	dev := nodeDevicesWithCapability("a",
		catalogPartitionedCard(h100Catalog, cardPartitionedLedgerWithAllocated(
			[]workercore.AcceleratorProfileCount{profileCount("1g.10gb", 1)},
			[]workercore.AcceleratorProfileCount{
				profileCount("1g.10gb", 6), profileCount("1g.20gb", 3),
				profileCount("2g.20gb", 2), profileCount("3g.40gb", 1),
			},
		)),
		catalogPartitionedCard(h100Catalog, cardPartitionedLedger()),
	)
	// Drop the second card's ledger row, as if the detector's spec write landed first.
	dev.Status.Groups[0].Accelerators = dev.Status.Groups[0].Accelerators[:1]

	_, _, _, partitioned := getAcceleratorResources([]workercore.Devices{dev}, testAcceleratorKey)
	wantView(t, partitioned.InstanceTypeResource, 1, 13, 14, "partitioned")
	assert.Equal(t, []workercore.AcceleratorProfileCount{profileCount("1g.10gb", 1)},
		partitioned.AllocatedProfiles, "allocatedProfiles")
	assert.Equal(t, []workercore.AcceleratorProfileCount{
		profileCount("1g.10gb", 13), profileCount("1g.20gb", 7), profileCount("2g.20gb", 5),
		profileCount("3g.40gb", 3), profileCount("4g.40gb", 1), profileCount("7g.80gb", 1),
	}, partitioned.RemainingProfiles, "remainingProfiles")
}

// TestAcceleratorViews_OnlyThePoolsOwnGroup pins that a node carrying two accelerator models feeds
// each pool only its own group. Folding both would inflate every scalar view, and — worse — surface
// the sibling model's profile NAMES in this pool's per-profile ledger, which the Instance webhook
// then rejects because they are absent from this pool's capability catalog
// (Status.Detail.SlicedDetail, itself scoped to the group).
func TestAcceleratorViews_OnlyThePoolsOwnGroup(t *testing.T) {
	dev := nodeDevicesWithCapability("a", catalogPartitionedCard(h100Catalog, cardPartitionedLedger(
		profileCount("1g.10gb", 7), profileCount("1g.20gb", 4), profileCount("2g.20gb", 3),
		profileCount("3g.40gb", 2), profileCount("4g.40gb", 1), profileCount("7g.80gb", 1),
	)))
	// A second model on the same node: an A100 in MIG mode, whose profiles this pool does not offer.
	other := nodeDevicesWithCapability("a", catalogPartitionedCard(
		[]workercore.AcceleratorPhysicalSlicedProfile{catalogProfile("1g.5gb", 7)},
		cardPartitionedLedger(profileCount("1g.5gb", 7)),
	))
	otherSpec, otherStatus := other.Spec.Groups[0], other.Status.Groups[0]
	otherSpec.ID, otherStatus.ID = "a100-40g", "a100-40g"
	dev.Spec.Groups = append(dev.Spec.Groups, otherSpec)
	dev.Status.Groups = append(dev.Status.Groups, otherStatus)

	_, _, _, partitioned := getAcceleratorResources([]workercore.Devices{dev}, testAcceleratorKey)
	wantView(t, partitioned.InstanceTypeResource, 1, 7, 7, "partitioned")
	assert.Equal(t, []workercore.AcceleratorProfileCount{
		profileCount("1g.10gb", 7), profileCount("1g.20gb", 4), profileCount("2g.20gb", 3),
		profileCount("3g.40gb", 2), profileCount("4g.40gb", 1), profileCount("7g.80gb", 1),
	}, partitioned.RemainingProfiles, "must not carry the sibling group's 1g.5gb")
}

// TestAcceleratorViews_PartitionProfileLedgerMultiNode pins that the per-profile ledger sums across
// nodes, like every other Remaining dimension.
func TestAcceleratorViews_PartitionProfileLedgerMultiNode(t *testing.T) {
	carved := cardPartitionedLedgerWithAllocated(
		[]workercore.AcceleratorProfileCount{profileCount("1g.10gb", 1)},
		[]workercore.AcceleratorProfileCount{profileCount("1g.10gb", 6), profileCount("3g.40gb", 1)},
	)
	devices := []workercore.Devices{
		nodeDevicesWithCapability("a", catalogPartitionedCard(h100Catalog, carved)),
		nodeDevicesWithCapability("b", catalogPartitionedCard(h100Catalog, carved)),
	}
	_, _, _, partitioned := getAcceleratorResources(devices, testAcceleratorKey)
	assert.Equal(t, []workercore.AcceleratorProfileCount{profileCount("1g.10gb", 2)},
		partitioned.AllocatedProfiles, "allocatedProfiles")
	assert.Equal(t, []workercore.AcceleratorProfileCount{
		profileCount("1g.10gb", 12), profileCount("1g.20gb", 0), profileCount("2g.20gb", 0),
		profileCount("3g.40gb", 2), profileCount("4g.40gb", 0), profileCount("7g.80gb", 0),
	}, partitioned.RemainingProfiles, "remainingProfiles")
}

func TestAcceleratorViews_ExcludesUnhealthyFromRemaining(t *testing.T) {
	t.Run("unpartitioned unhealthy card keeps Capacity but contributes zero Remaining and OnceMaxRequest", func(t *testing.T) {
		healthy := unpartitionedCard(cardFree())
		unhealthy := unpartitionedCard(cardFree())
		unhealthy.capability.Unhealthy = true
		dev := nodeDevicesWithCapability("a", healthy, unhealthy)

		exclusive, shared, sliced, _ := getAcceleratorResources([]workercore.Devices{dev}, testAcceleratorKey)
		wantView(t, exclusive, 1, 1, 2, "exclusive")
		wantView(t, shared, 1, 10, 20, "shared")
		wantView(t, sliced, 100, 100, 200, "sliced")
	})

	t.Run("partitioned unhealthy card keeps Capacity and AllocatedProfiles with zero Remaining", func(t *testing.T) {
		healthy := catalogPartitionedCard(h100Catalog, cardPartitionedLedger(
			profileCount("1g.10gb", 7), profileCount("3g.40gb", 2),
		))
		unhealthy := catalogPartitionedCard(h100Catalog, cardPartitionedLedgerWithAllocated(
			[]workercore.AcceleratorProfileCount{profileCount("1g.10gb", 5)},
			[]workercore.AcceleratorProfileCount{profileCount("1g.10gb", 2)},
		))
		unhealthy.capability.Unhealthy = true

		dev := nodeDevicesWithCapability("a", healthy, unhealthy)
		_, _, _, partitioned := getAcceleratorResources([]workercore.Devices{dev}, testAcceleratorKey)
		wantView(t, partitioned.InstanceTypeResource, 1, 7, 14, "partitioned")
		assert.Equal(t, []workercore.AcceleratorProfileCount{profileCount("1g.10gb", 5)}, partitioned.AllocatedProfiles)
		assert.Equal(t, []workercore.AcceleratorProfileCount{
			profileCount("1g.10gb", 7), profileCount("1g.20gb", 0), profileCount("2g.20gb", 0),
			profileCount("3g.40gb", 2), profileCount("4g.40gb", 0), profileCount("7g.80gb", 0),
		}, partitioned.RemainingProfiles)

		// All partitioned cards unhealthy: onceMaxRequest and remaining drop to zero.
		allUnhealthy := nodeDevicesWithCapability("a", unhealthy)
		_, _, _, partDown := getAcceleratorResources([]workercore.Devices{allUnhealthy}, testAcceleratorKey)
		wantView(t, partDown.InstanceTypeResource, 0, 0, 7, "all-unhealthy partitioned")
		assert.Equal(t, []workercore.AcceleratorProfileCount{profileCount("1g.10gb", 5)}, partDown.AllocatedProfiles)

		// Idle unhealthy partitioned card with nil RemainingProfiles (PartitionLedgerReady == false)
		// must not fall back to the static catalog ceiling.
		idleUnhealthy := catalogPartitionedCard(h100Catalog, cardPartitionedLedgerWithAllocated(nil, nil))
		idleUnhealthy.capability.Unhealthy = true
		idleDev := nodeDevicesWithCapability("a", idleUnhealthy)
		_, _, _, partIdleDown := getAcceleratorResources([]workercore.Devices{idleDev}, testAcceleratorKey)
		wantView(t, partIdleDown.InstanceTypeResource, 0, 0, 7, "idle unhealthy partitioned")
		assert.Empty(t, partIdleDown.AllocatedProfiles)
		assert.Equal(t, []workercore.AcceleratorProfileCount{
			profileCount("1g.10gb", 0), profileCount("1g.20gb", 0), profileCount("2g.20gb", 0),
			profileCount("3g.40gb", 0), profileCount("4g.40gb", 0), profileCount("7g.80gb", 0),
		}, partIdleDown.RemainingProfiles)
	})
}

// TestPublishPartitionProfileNames pins the profile-name boundary on the user-facing side of
// the status. All three partition views are assembled from the Devices ledger, which carries
// the manufacturer's own spelling, but they are the menu a user reads to pick a profile — and
// the name picked has to read the same way as the resource key it becomes.
func TestPublishPartitionProfileNames(t *testing.T) {
	cases := []struct {
		name         string
		manufacturer string
		// vendorNames are the profile names as the ledger carries them; every view is seeded
		// with all of them, since they cross the boundary together or not at all.
		vendorNames []string
		wantNames   []string
	}{
		{
			name:         "a separator-less manufacturer publishes the separator",
			manufacturer: nodefeature.ManufacturerTHead,
			vendorNames:  []string{"4g48gb", "8g96gb"},
			wantNames:    []string{"4g.48gb", "8g.96gb"},
		},
		{
			name:         "a manufacturer writing the separator is untouched",
			manufacturer: nodefeature.ManufacturerNVIDIA,
			vendorNames:  []string{"1g.10gb", "3g.40gb"},
			wantNames:    []string{"1g.10gb", "3g.40gb"},
		},
		{
			name:         "a profile of another shape is untouched",
			manufacturer: nodefeature.ManufacturerTHead,
			vendorNames:  []string{"1c.12g"},
			wantNames:    []string{"1c.12g"},
		},
		{
			// No matching flavor yet, so nothing names the manufacturer. Leave the names alone
			// and converge on a later reconcile rather than publish a guess.
			name:         "a status with no detail yet is left alone",
			manufacturer: "",
			vendorNames:  []string{"4g48gb"},
			wantNames:    []string{"4g48gb"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var st workercore.InstanceTypeStatus
			st.Detail.Manufacturer = c.manufacturer
			for i, n := range c.vendorNames {
				st.Detail.SlicedDetail.Physical.Profiles = append(st.Detail.SlicedDetail.Physical.Profiles,
					workercore.AcceleratorSlicedPhysicalDetailProfile{Name: n, Count: int32(i + 1)})
				st.AcceleratorPartitioned.AllocatedProfiles = append(
					st.AcceleratorPartitioned.AllocatedProfiles, profileCount(n, int32(i+1)),
				)
				st.AcceleratorPartitioned.RemainingProfiles = append(
					st.AcceleratorPartitioned.RemainingProfiles, profileCount(n, int32(i+1)),
				)
			}

			publishPartitionProfileNames(&st)

			offered := make([]string, 0, len(st.Detail.SlicedDetail.Physical.Profiles))
			for _, p := range st.Detail.SlicedDetail.Physical.Profiles {
				offered = append(offered, p.Name)
			}
			assert.Equal(t, c.wantNames, offered, "the offered inventory")

			for view, counts := range map[string][]workercore.AcceleratorProfileCount{
				"allocatedProfiles": st.AcceleratorPartitioned.AllocatedProfiles,
				"remainingProfiles": st.AcceleratorPartitioned.RemainingProfiles,
			} {
				names := make([]string, 0, len(counts))
				for _, p := range counts {
					names = append(names, p.Name)
				}
				assert.Equal(t, c.wantNames, names, view)
				assert.True(t, slices.IsSorted(names), "%s stays name-sorted after publishing", view)
			}
		})
	}
}

// TestClusterQueueCPUResource pins the non-accelerated CPU view: capacity is the
// summed nominal CPU quota, remaining subtracts the reservation, and once-max is the
// largest single node's core count (from a flavor name) bounded by remaining.
func TestClusterQueueCPUResource(t *testing.T) {
	mkCQ := func(reservation *resource.Quantity) *kueue.ClusterQueue {
		cq := &kueue.ClusterQueue{
			Spec: kueue.ClusterQueueSpec{
				ResourceGroups: []kueue.ResourceGroup{{
					CoveredResources: []core.ResourceName{core.ResourceCPU},
					Flavors: []kueue.FlavorQuotas{{
						Name:      "gpustack-generic-linux-amd64-16c",
						Resources: []kueue.ResourceQuota{{Name: core.ResourceCPU, NominalQuota: resource.MustParse("48")}},
					}},
				}},
			},
		}
		if reservation != nil {
			cq.Status.FlavorsReservation = []kueue.FlavorUsage{{
				Name:      "gpustack-generic-linux-amd64-16c",
				Resources: []kueue.ResourceUsage{{Name: core.ResourceCPU, Total: *reservation}},
			}}
		}
		return cq
	}

	t.Run("no reservation: orm is the per-node core count", func(t *testing.T) {
		got := getCPUResource(mkCQ(nil), false)
		wantView(t, got, 16, 48, 48, "cpu")
	})
	t.Run("reservation reduces remaining; orm stays at the per-node count", func(t *testing.T) {
		got := getCPUResource(mkCQ(ptr.To(resource.MustParse("8"))), false)
		wantView(t, got, 16, 40, 48, "cpu")
	})
	t.Run("orm is bounded by remaining when little is left", func(t *testing.T) {
		got := getCPUResource(mkCQ(ptr.To(resource.MustParse("40"))), false)
		wantView(t, got, 8, 8, 48, "cpu")
	})
}

func TestPoolDevicesSelector(t *testing.T) {
	key := nodefeature.AcceleratableFeatureLabelPrefix + "nvidia-a10g"
	t.Run("extracts feature key + os/arch and adds managed", func(t *testing.T) {
		sel := poolDevicesSelector(map[string]string{
			key:                  "true",
			key + ".count":       "8",
			key + ".capacity":    "16",
			core.LabelOSStable:   "linux",
			core.LabelArchStable: "amd64",
		})
		assert.Equal(t, map[string]string{
			key:                        "true",
			core.LabelOSStable:         "linux",
			core.LabelArchStable:       "amd64",
			systemname.ManagedLabelKey: "true",
		}, sel)
	})
	t.Run("nil when no feature key (never matches every Devices)", func(t *testing.T) {
		assert.Nil(t, poolDevicesSelector(map[string]string{
			core.LabelOSStable:   "linux",
			core.LabelArchStable: "amd64",
		}))
	})
}

func TestParseNodeFlavorCount(t *testing.T) {
	cases := map[string]int64{
		"gpustack-generic-linux-amd64-16c":                       16,
		"gpustack-nvidia-a10g-linux-amd64-4d":                    4,
		"gpustack-amd-epyc-7763-linux-amd64-64c":                 64,
		"gpustack-generic-linux-amd64-2c-p-profilehash":          2,
		"gpustack-nvidia-a10g-linux-amd64-1d-p-profilehash":      1,
		"gpustack-generic-linux-amd64-4c-fnv64-123456789012345c": 4,
		"gpustack-generic-linux-amd64":                           0,
		"":                                                       0,
		"garbage":                                                0,
	}
	for name, want := range cases {
		assert.Equalf(t, want, parseNodeFlavorCount(name), "name %q", name)
	}
}

// TestInstanceTypeReconciler_PublishesEntranceOutsideBothBranches pins WHERE the entrance
// assignment sits, which is what gives the Instance controller's entrance requeue a terminus.
//
// computeStatus has two branches a status field can end up inside — `if acceleratable` and
// `if !draining` — and status.entrance is deliberately outside both, so a CPU-only type and a
// draining queue publish one too. Moving the assignment into either branch turns that requeue into
// a busy-wait for whatever the branch excludes, so all four combinations are asserted here rather
// than the one a happy-path fixture would cover.
func TestInstanceTypeReconciler_PublishesEntranceOutsideBothBranches(t *testing.T) {
	cases := []struct {
		name          string
		acceleratable bool
		draining      bool
	}{
		{"cpu-only, queue open", false, false},
		{"cpu-only, queue draining", false, true},
		{"accelerated, queue open", true, false},
		{"accelerated, queue draining", true, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			it := &workercore.InstanceType{
				ObjectMeta: meta.ObjectMeta{Name: "pool"},
				Spec:       workercore.InstanceTypeSpec{Acceleratable: c.acceleratable},
			}
			cq := &kueue.ClusterQueue{ObjectMeta: meta.ObjectMeta{Name: "pool"}}
			if c.draining {
				cq.Spec.StopPolicy = ptr.To(kueue.HoldAndDrain)
			}
			cli := buildInstanceTypeClient(it, cq)
			r := &InstanceTypeReconciler{Client: cli, APIReader: cli}

			st := r.computeStatus(context.Background(), it, cq, false)
			assert.NotEmpty(t, st.Entrance,
				"every type publishes an entrance, whatever its shape and whatever its queue is doing")
		})
	}
}

func buildInstanceTypeClient(objs ...ctrlcli.Object) ctrlcli.Client {
	return ctrlfake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjectTracker(clitesting.NewObjectTracker(scheme.Scheme, scheme.Codecs.UniversalDecoder())).
		WithObjects(objs...).
		WithStatusSubresource(&workercore.InstanceType{}, &workercore.AcceleratorType{}).
		Build()
}

func reconcileInstanceTypeN(t *testing.T, cli ctrlcli.Client, name string, n int) {
	t.Helper()
	r := &InstanceTypeReconciler{Client: cli, APIReader: cli}
	for range n {
		_, err := r.Reconcile(context.Background(),
			ctrlreconcile.Request{NamespacedName: ctrlcli.ObjectKey{Name: name}})
		require.NoError(t, err)
	}
}

// TestInstanceTypeReconciler_CreatesClusterQueue pins that an admin InstanceType gets a
// backing ClusterQueue carrying the schedule labels derived from its spec identity, the
// entrance label, a Hold marked as the NodeQueueReconciler's, and the fixed no-borrow isolation
// policy stamped into the spec at creation (not gated by derived-from-node) — but no resource groups (the
// NodeQueueReconciler owns the quota) and no unit-spec notes. The finalizer holds the type.
func TestInstanceTypeReconciler_CreatesClusterQueue(t *testing.T) {
	key := "generic"
	name := nodeQueueName(key)
	it := &workercore.InstanceType{
		ObjectMeta: meta.ObjectMeta{Name: name},
		Spec: workercore.InstanceTypeSpec{
			// The schedule labels are derived from the spec identity, not the metadata labels.
			GeneralGroup: key,
			OS:           "linux",
			Arch:         "amd64",
			// A non-accelerated type's unit is one CPU core.
			UnitResources: workercore.InstanceTypeUnitResources{CPU: "1", RAM: "8Gi"},
			LocalStorage:  "64Gi",
		},
	}
	cli := buildInstanceTypeClient(it)
	reconcileInstanceTypeN(t, cli, name, 3)

	cq := new(kueue.ClusterQueue)
	require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKey{Name: name}, cq))
	// Unaware (the unit binary default): a generic pool collapses to the acceleratable=false
	// discriminator, carrying no general.* key.
	assert.Equal(t, "false", cq.Labels[nodefeature.NodeAcceleratableLabelKey], "queue carries the acceleratable=false discriminator")
	assert.NotContains(t, cq.Labels, featureKeyLabel(false, key), "collapsed pool carries no general key")
	require.NotNil(t, cq.Spec.StopPolicy)
	assert.Equal(t, kueue.Hold, *cq.Spec.StopPolicy, "created held: a queue without resource groups admits every Workload")
	assert.Equal(t, "true", cq.Annotations[_TASQueueEmptyPlanHoldAnnotation], "the NodeQueueReconciler lifts the Hold")
	assert.False(t, getInstanceType(t, cli, name).Spec.Inactive, "the Hold is not mirrored into Inactive")
	assert.Empty(t, cq.Spec.ResourceGroups, "no resource groups (the NodeQueueReconciler owns the quota)")

	// The fixed no-borrow isolation policy is stamped at creation even for an admin
	// (non-derived) InstanceType.
	assert.Empty(t, cq.Spec.CohortName, "no cohort (isolated)")
	require.NotNil(t, cq.Spec.FlavorFungibility)
	assert.Equal(t, kueue.TryNextFlavor, cq.Spec.FlavorFungibility.WhenCanBorrow, "try next flavor before borrowing")
	require.NotNil(t, cq.Spec.Preemption)
	assert.Equal(t, kueue.PreemptionPolicyNever, cq.Spec.Preemption.ReclaimWithinCohort, "never reclaim within cohort")
	assert.Equal(t, kueue.PreemptionPolicyLowerPriority, cq.Spec.Preemption.WithinClusterQueue, "preempt lower priority in-queue")

	_, notes := systemmeta.DescribeResource(cq)
	assert.NotContains(t, notes, "unitCPU", "unit spec is not a queue note")
	assert.NotContains(t, notes, "unitRAM", "unit spec is not a queue note")
	assert.NotContains(t, notes, "localStorage", "unit spec is not a queue note")

	got := new(workercore.InstanceType)
	require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKey{Name: name}, got))
	assert.True(t, systemmeta.IsLocked(got), "finalizer held")
}

// TestInstanceTypeReconciler_RecreatesDeletedClusterQueue pins that an accidental delete of a
// live InstanceType's backing ClusterQueue self-heals: the next reconcile recreates the queue
// (the reconciler cares that the queue exists, not that it was never touched).
func TestInstanceTypeReconciler_RecreatesDeletedClusterQueue(t *testing.T) {
	key := "generic"
	name := nodeQueueName(key)
	it := &workercore.InstanceType{
		ObjectMeta: meta.ObjectMeta{Name: name},
		Spec: workercore.InstanceTypeSpec{
			GeneralGroup:  key,
			OS:            "linux",
			Arch:          "amd64",
			UnitResources: workercore.InstanceTypeUnitResources{CPU: "1", RAM: "2Gi"},
			LocalStorage:  "100Gi",
		},
	}
	cli := buildInstanceTypeClient(it)
	reconcileInstanceTypeN(t, cli, name, 2)

	// A user accidentally deletes the backing queue while the InstanceType still lives.
	cq, err := getClusterQueue(t, cli, name)
	require.NoError(t, err)
	require.NoError(t, cli.Delete(context.Background(), cq))
	_, err = getClusterQueue(t, cli, name)
	require.True(t, kerrors.IsNotFound(err), "queue is gone before the reconcile")

	reconcileInstanceTypeN(t, cli, name, 1)

	_, err = getClusterQueue(t, cli, name)
	require.NoError(t, err, "backing queue recreated after an accidental deletion")
}

// TestInstanceTypeReconciler_RepointsFeatureKeyOnGroupChange pins that changing an InstanceType's
// accelerator group resolves its backing ClusterQueue to the new canonical pool queue name and
// stamps the updated feature-key label on that canonical queue.
func TestInstanceTypeReconciler_RepointsFeatureKeyOnGroupChange(t *testing.T) {
	name := "gpustack--nvidia-a10g-linux-amd64"
	it := &workercore.InstanceType{
		ObjectMeta: meta.ObjectMeta{Name: name},
		Spec: workercore.InstanceTypeSpec{
			AcceleratorGroup: "nvidia-a10g", Acceleratable: true, OS: "linux", Arch: "amd64",
			UnitResources: workercore.InstanceTypeUnitResources{CPU: "1", RAM: "2Gi"},
			LocalStorage:  "100Gi",
		},
	}
	cli := buildInstanceTypeClient(it)
	reconcileInstanceTypeN(t, cli, name, 2)

	cq, err := getClusterQueue(t, cli, name)
	require.NoError(t, err)
	require.Equal(t, "true", cq.Labels[featureKeyLabel(true, "nvidia-a10g")], "initial feature key")

	// Admin re-points the accelerator group; the canonical pool queue name follows the new group.
	got := getInstanceType(t, cli, name)
	got.Spec.AcceleratorGroup = "nvidia-a10g-v2"
	require.NoError(t, cli.Update(context.Background(), got))
	reconcileInstanceTypeN(t, cli, name, 2)

	newCQName := InstanceTypePoolQueueName(context.Background(), got)
	cq, err = getClusterQueue(t, cli, newCQName)
	require.NoError(t, err)
	assert.Equal(t, "true", cq.Labels[featureKeyLabel(true, "nvidia-a10g-v2")], "feature key re-pointed")
	assert.NotContains(t, cq.Labels, featureKeyLabel(true, "nvidia-a10g"), "stale feature key pruned")
}

// TestInstanceTypeReconciler_RequeuesWhileBackingQueueTerminating pins that a backing queue
// caught mid-deletion (held by a finalizer, as Kueue holds it while draining) under a live
// InstanceType makes the reconcile requeue — it does not recreate under the same name yet, nor
// refresh status from the dying queue. Recreation happens on the later reconcile that finds it
// gone (covered by _RecreatesDeletedClusterQueue).
func TestInstanceTypeReconciler_RequeuesWhileBackingQueueTerminating(t *testing.T) {
	key := "generic"
	name := nodeQueueName(key)
	it := &workercore.InstanceType{
		ObjectMeta: meta.ObjectMeta{Name: name, Finalizers: []string{systemmeta.LockedResourceFinalizer}},
		Spec: workercore.InstanceTypeSpec{
			GeneralGroup: key, OS: "linux", Arch: "amd64",
			UnitResources: workercore.InstanceTypeUnitResources{CPU: "1", RAM: "2Gi"},
			LocalStorage:  "100Gi",
		},
	}
	cq := newInstanceTypeQueue(key, false)
	now := meta.Now()
	cq.DeletionTimestamp = &now
	cq.Finalizers = []string{"kueue.x-k8s.io/resource-in-use"} // held (draining) so it lingers
	cli := buildInstanceTypeClient(it, cq)

	r := &InstanceTypeReconciler{Client: cli, APIReader: cli}
	res, err := r.Reconcile(context.Background(),
		ctrlreconcile.Request{NamespacedName: ctrlcli.ObjectKey{Name: name}})
	require.NoError(t, err)
	assert.Positive(t, res.RequeueAfter, "requeues while the backing queue is terminating")

	got, err := getClusterQueue(t, cli, name)
	require.NoError(t, err, "terminating queue left to finish, not recreated under the same name")
	assert.NotNil(t, got.DeletionTimestamp, "the same terminating queue is still there")
}

// TestInstanceTypeReconciler_MaterializesStatus pins that the accelerated three-view is
// written to the InstanceType status from the Devices ledger. computeStatus reads
// acceleratable-ness from the spec (the defaulting webhook fills it at admission; a fake
// client does not), so the fixture sets it.Spec.Acceleratable directly. The reconciler no
// longer refreshes the hardware-descriptor spec from the queue notes.
func TestInstanceTypeReconciler_MaterializesStatus(t *testing.T) {
	key := "nvidia-a10g"
	name := nodeQueueName(key)
	featureKey := featureKeyLabel(true, key)
	poolLabels := map[string]string{
		featureKey:           "true",
		core.LabelOSStable:   "linux",
		core.LabelArchStable: "amd64",
	}

	cq := &kueue.ClusterQueue{ObjectMeta: meta.ObjectMeta{Name: name, Labels: poolLabels}}
	systemmeta.NoteResource(cq, _ClusterQueueResType, nil)

	devLabels := map[string]string{
		featureKey:                 "true",
		core.LabelOSStable:         "linux",
		core.LabelArchStable:       "amd64",
		systemname.ManagedLabelKey: "true",
	}
	dev := nodeDevicesWithCapability("node-a", unpartitionedCards(repeatCard(8, cardFree())...)...)
	dev.Labels = devLabels

	it := &workercore.InstanceType{
		ObjectMeta: meta.ObjectMeta{
			Name:       name,
			Labels:     poolLabels,
			Finalizers: []string{systemmeta.LockedResourceFinalizer},
		},
		Spec: workercore.InstanceTypeSpec{
			AcceleratorGroup: key,
			Acceleratable:    true,
			OS:               "linux",
			Arch:             "amd64",
		},
	}
	cli := buildInstanceTypeClient(it, cq, &dev)
	reconcileInstanceTypeN(t, cli, name, 4)

	got := new(workercore.InstanceType)
	require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKey{Name: name}, got))

	assert.Equal(t, nodefeature.FormatLocalQueueName(name), got.Status.Entrance,
		"status advertises the entrance LocalQueue name")

	assert.Equal(t, int64(8), got.Status.Accelerator.Remaining.Value(), "8 free cards exclusive")
	assert.Equal(t, int64(8), got.Status.Accelerator.Capacity.Value())
	assert.Equal(t, int64(80), got.Status.AcceleratorShared.Capacity.Value(), "×10 shared capacity")
	// The whole-card views need only the ledger; the logical-slice view needs a card that
	// reports the capability, and this fixture carries no Devices.Spec to report it in. See
	// TestAcceleratorFourViews_NeitherFamilyCard for the capability-gated derivation itself.
	assert.Equal(t, int64(800), got.Status.AcceleratorSliced.Capacity.Value(), "×100 sliced capacity")
}

// TestInstanceTypeReconciler_StatusFreshOnLedgerChange pins the watch-freshness
// contract the materialized CRD buys (Direction 2): a pod alloc/free moves the Devices
// ledger, and the reconcile that observes the change rewrites .status — so a native
// watch on the InstanceType sees the new three-view. A reconcile that observes no
// ledger change writes nothing (the DeepEqual guard), so watchers get no spurious event.
func TestInstanceTypeReconciler_StatusFreshOnLedgerChange(t *testing.T) {
	key := "nvidia-a10g"
	name := nodeQueueName(key)
	featureKey := featureKeyLabel(true, key)
	poolLabels := map[string]string{
		featureKey:           "true",
		core.LabelOSStable:   "linux",
		core.LabelArchStable: "amd64",
	}

	cq := &kueue.ClusterQueue{ObjectMeta: meta.ObjectMeta{Name: name, Labels: poolLabels}}
	systemmeta.NoteResource(cq, _ClusterQueueResType, nil)

	devLabels := map[string]string{
		featureKey:                 "true",
		core.LabelOSStable:         "linux",
		core.LabelArchStable:       "amd64",
		systemname.ManagedLabelKey: "true",
	}
	// No capability side: this test REWRITES the ledger through cli.Update, and the fake
	// client's field manager cannot traverse a Spec-bearing Devices (Accelerator.Memory is a
	// uint64, which structured-merge-diff rejects). The whole-card views need only the ledger,
	// which is all the freshness contract below follows.
	dev := nodeDevices("node-a", devLabels, repeatCard(8, cardFree())...)

	it := &workercore.InstanceType{
		ObjectMeta: meta.ObjectMeta{
			Name:       name,
			Labels:     poolLabels,
			Finalizers: []string{systemmeta.LockedResourceFinalizer},
		},
		Spec: workercore.InstanceTypeSpec{
			AcceleratorGroup: key,
			Acceleratable:    true,
			OS:               "linux",
			Arch:             "amd64",
		},
	}
	cli := buildInstanceTypeClient(it, cq, &dev)

	// Settle: 8 free cards → the exclusive view reports 8 free whole cards.
	reconcileInstanceTypeN(t, cli, name, 4)
	assert.Equal(t, int64(8), getInstanceType(t, cli, name).Status.Accelerator.Remaining.Value(),
		"initial exclusive view = 8 free cards")

	// A no-op reconcile (ledger unchanged) must not rewrite .status: no write means no
	// spurious watch event.
	rv := getInstanceType(t, cli, name).ResourceVersion
	reconcileInstanceTypeN(t, cli, name, 2)
	assert.Equal(t, rv, getInstanceType(t, cli, name).ResourceVersion,
		"unchanged ledger writes no status (DeepEqual guard)")

	// A pod alloc moves the ledger (2 exclusive, 2 shared with 9 shares free, 4 free =
	// the step-2 oracle); the whole-card views move within the reconcile.
	setNodeDevicesLedger(t, cli, "node-a",
		concatCards(repeatCard(2, cardExclusive()), repeatCard(2, cardShared(9)), repeatCard(4, cardFree())))
	reconcileInstanceTypeN(t, cli, name, 2)
	moved := getInstanceType(t, cli, name)
	assert.Equal(t, int64(4), moved.Status.Accelerator.Remaining.Value(), "alloc drops exclusive to 4")
	assert.Equal(t, int64(58), moved.Status.AcceleratorShared.Remaining.Value(), "alloc moves shared to 58")
	assert.Equal(t, int64(0), moved.Status.AcceleratorSliced.Remaining.Value(),
		"no card reports a logical-slicing capability here, so the sliced view stays zero")
	assert.NotEqual(t, rv, moved.ResourceVersion, "status rewritten within the reconcile")

	// A pod free returns the ledger to 8 free cards; the view recovers.
	setNodeDevicesLedger(t, cli, "node-a", repeatCard(8, cardFree()))
	reconcileInstanceTypeN(t, cli, name, 2)
	assert.Equal(t, int64(8), getInstanceType(t, cli, name).Status.Accelerator.Remaining.Value(),
		"free restores the exclusive view to 8")
}

// TestInstanceTypeReconciler_ComputesDetail pins the observed Status.Detail backfill: an accelerated
// type gains its hardware descriptor (manufacturer/product/family + per-card memory/cores + the
// pool-aggregated SlicedDetail) from the matched ResourceFlavor's notes and the Devices ledger, the
// DisplayName defaults to the observed Product, and the Detail is recomputed every reconcile (it
// lives in computeStatus, so a second pass never erases it). A CPU-manufacturer-agnostic collapsed
// pool has no representative flavor, so its Detail stays empty and its DisplayName defaults to the
// "CPU-only" sentinel — its queue still activates.
func TestInstanceTypeReconciler_ComputesDetail(t *testing.T) {
	t.Run("accelerated type gains accelerator Detail and it persists across reconciles", func(t *testing.T) {
		key := "nvidia-a10g"
		name := nodeQueueName(key)
		featureKey := featureKeyLabel(true, key)
		poolLabels := map[string]string{
			featureKey:           "true",
			core.LabelOSStable:   "linux",
			core.LabelArchStable: "amd64",
		}

		cq := &kueue.ClusterQueue{ObjectMeta: meta.ObjectMeta{Name: name, Labels: poolLabels}}
		systemmeta.NoteResource(cq, _ClusterQueueResType, nil)

		rf := newNodesFlavor("gpustack-nvidia-a10g-linux-amd64-2d", key, 2, 2,
			accelerated(nodefeature.ManufacturerNVIDIA),
			withNotes(map[string]string{
				"product": "A10G", "family": "Ampere", "memory": "24576Mi", "cores": "9216",
			}))

		// The Devices ledger carries the per-card slicing detail (Spec.Groups) the reconciler
		// aggregates into SlicedDetail, plus the pool labels listFlavorPoolDevices selects on. The
		// group ID is the bare model ("a10g"); Manufacturer+"-"+ID reconstructs the accelerator key.
		poolDeviceLabels := map[string]string{
			featureKey:                 "true",
			core.LabelOSStable:         "linux",
			core.LabelArchStable:       "amd64",
			systemname.ManagedLabelKey: "true",
		}
		groupA := slicedGroup(nodefeature.ManufacturerNVIDIA, "a10g",
			logicalCard("0", 128, true), logicalCard("1", 128, true))
		groupA.RuntimeVersion = "12.9"
		dev := devicesWithGroups("node-a", groupA)
		dev.Labels = poolDeviceLabels

		// A SECOND NODE IN THE SAME POOL, mid driver rollout: same accelerator group, an OLDER
		// runtime, and no cards -- so it changes the runtime-version aggregate without touching the
		// SlicedDetail assertions below. Two DIFFERENT versions is what gives the value assertions
		// below their discriminating power: with one node the list's first and last elements are the
		// same element, and a single value taken from the wrong end would still match.
		groupB := slicedGroup(nodefeature.ManufacturerNVIDIA, "a10g")
		groupB.RuntimeVersion = "12.4"
		devB := devicesWithGroups("node-b", groupB)
		devB.Labels = poolDeviceLabels

		it := &workercore.InstanceType{
			ObjectMeta: meta.ObjectMeta{
				Name:       name,
				Labels:     poolLabels,
				Finalizers: []string{systemmeta.LockedResourceFinalizer},
			},
			Spec: workercore.InstanceTypeSpec{
				AcceleratorGroup: key, Acceleratable: true, OS: "linux", Arch: "amd64",
			},
		}
		cli := buildInstanceTypeClient(it, cq, rf, dev, devB)
		reconcileInstanceTypeN(t, cli, name, 4)

		got := getInstanceType(t, cli, name)
		d := got.Status.Detail
		assert.Equal(t, nodefeature.ManufacturerNVIDIA, d.Manufacturer, "manufacturer from the flavor note")
		assert.Equal(t, "A10G", d.Product, "product from the flavor note")
		assert.Equal(t, "Ampere", d.Family, "family from the flavor note")
		assert.Equal(t, "24576Mi", d.Memory, "per-card VRAM from the flavor note")
		assert.Equal(t, "9216", d.Cores, "cores from the flavor note")
		assert.Equal(t, int32(256), d.SlicedDetail.Logical.Count,
			"SlicedDetail sums the two logically sliceable cards' counts (2×128)")
		assert.True(t, d.SlicedDetail.Logical.CoresPercentageOvercommit,
			"SlicedDetail carries the overcommit flag")

		// The two runtime-version fields, and the invariant that ties them together. The pool
		// disagrees, so the list has both versions ascending and the single value is the older one:
		// the only version whose image both nodes can run.
		assert.Equal(t, []string{"12.4", "12.9"}, d.RuntimeVersions,
			"every distinct version the pool reports, ascending")
		assert.Equal(t, "12.4", d.RuntimeVersion,
			"the minimum, because admission picks the node after the image is already fixed")
		// THE INVARIANT, AND IT HAS NO DISCRIMINATING POWER TODAY. The two assertions above pin both
		// fields to exact values, so every mutation that breaks the invariant is already red before
		// reaching this line, and deleting this line would change nothing. It is kept because it
		// states a RELATION instead of a value: when this case's versions are legitimately updated,
		// the assertions above are rewritten and this one still holds the two fields together.
		// Do not read it as a guard that catches something the rest of this case misses.
		require.NotEmpty(t, d.RuntimeVersions, "an empty list would panic on the index below")
		assert.Equal(t, d.RuntimeVersions[0], d.RuntimeVersion,
			"a redundant field with nothing holding it is two facts that can contradict each other, "+
				"so the single value must be the list's first element")
		assert.Len(t, d.RuntimeVersions, 2,
			"a consumer reads disagreement as len() > 1, which is a length comparison rather than "+
				"a second copy of the aggregation")

		// The Detail lives in computeStatus, so later reconciles recompute it identically — never
		// erase it — and a stable status writes nothing (the DeepEqual guard).
		rv := got.ResourceVersion
		reconcileInstanceTypeN(t, cli, name, 2)
		again := getInstanceType(t, cli, name)
		assert.Equal(t, rv, again.ResourceVersion, "a stable Detail writes nothing (DeepEqual guard)")
		assert.Equal(t, "A10G", again.Status.Detail.Product, "Detail is not erased on a later reconcile")
		assert.Equal(t, int32(256), again.Status.Detail.SlicedDetail.Logical.Count,
			"SlicedDetail is not erased on a later reconcile")
	})

	t.Run("generic collapsed pool: empty Detail, queue is created (not deadlocked)", func(t *testing.T) {
		key := "generic"
		name := nodeQueueName(key)
		it := &workercore.InstanceType{
			ObjectMeta: meta.ObjectMeta{Name: name, Finalizers: []string{systemmeta.LockedResourceFinalizer}},
			Spec: workercore.InstanceTypeSpec{
				GeneralGroup: key, OS: "linux", Arch: "amd64",
				UnitResources: workercore.InstanceTypeUnitResources{CPU: "1", RAM: "2Gi"},
				LocalStorage:  "100Gi",
			},
		}
		cli := buildInstanceTypeClient(it)
		reconcileInstanceTypeN(t, cli, name, 4)

		got := getInstanceType(t, cli, name)
		assert.Equal(t, workercore.InstanceTypeDetail{}, got.Status.Detail,
			"a collapsed generic pool has no representative flavor, so Detail stays empty")

		cq, err := getClusterQueue(t, cli, name)
		require.NoError(t, err, "the queue is created despite the empty Detail (not deadlocked)")
		require.NotNil(t, cq.Spec.StopPolicy)
		assert.Equal(t, kueue.Hold, *cq.Spec.StopPolicy, "queue is held until the NodeQueueReconciler fills it")
	})
}

// TestFoldDetailCPU pins the cpuDetail note → Status.Detail folding: an accelerated flavor's note
// (an InstanceTypeAcceleratorCPU carrying the CPU's own manufacturer/product/family) folds into
// the accelerator's CPU; a CPU flavor's note (a plain InstanceTypeCPU) folds into the top-level
// CPU; a malformed or empty note leaves the Detail untouched. (The awareness gate that selects
// which branch runs mirrors the flavor reconciler's cpuDetail producer, covered there.)
func TestFoldDetailCPU(t *testing.T) {
	t.Run("accelerated note folds into the accelerator CPU", func(t *testing.T) {
		note := string(json.ShouldMarshal(workercore.InstanceTypeAcceleratorCPU{
			Manufacturer:    "amd",
			Product:         "EPYC 7763",
			InstanceTypeCPU: workercore.InstanceTypeCPU{PhysicalCores: "64"},
		}))
		var d workercore.InstanceTypeDetail
		foldDetailCPU(&d, note, true)
		assert.Equal(t, "amd", d.CPU.Manufacturer)
		assert.Equal(t, "EPYC 7763", d.CPU.Product)
		assert.Equal(t, "64", d.CPU.PhysicalCores)
		assert.Empty(t, d.PhysicalCores, "the top-level CPU is untouched on the accelerated path")
	})
	t.Run("cpu-only note folds into the top-level CPU", func(t *testing.T) {
		note := string(json.ShouldMarshal(workercore.InstanceTypeCPU{PhysicalCores: "32", LogicalCores: "64"}))
		var d workercore.InstanceTypeDetail
		foldDetailCPU(&d, note, false)
		assert.Equal(t, "32", d.PhysicalCores)
		assert.Equal(t, "64", d.LogicalCores)
	})
	t.Run("empty and malformed notes leave the detail untouched", func(t *testing.T) {
		var d workercore.InstanceTypeDetail
		foldDetailCPU(&d, "", false)
		foldDetailCPU(&d, "{not json", false)
		foldDetailCPU(&d, "{not json", true)
		assert.Equal(t, workercore.InstanceTypeDetail{}, d)
	})
}

// TestInstanceTypeReconciler_TeardownFinalizer pins the delete handshake: deleting an
// InstanceType deletes the backing queue (the NodeQueueReconciler drains it in-cluster) and
// releases the finalizer once the queue has actually disappeared.
func TestInstanceTypeReconciler_TeardownFinalizer(t *testing.T) {
	key := "generic"
	name := nodeQueueName(key)
	it := &workercore.InstanceType{
		ObjectMeta: meta.ObjectMeta{
			Name:       name,
			Finalizers: []string{systemmeta.LockedResourceFinalizer},
		},
	}
	// No finalizer on the queue: our delete removes it at once (in-cluster Kueue's finalizer
	// would hold it until drained).
	cq := &kueue.ClusterQueue{ObjectMeta: meta.ObjectMeta{Name: name}}
	systemmeta.NoteResource(cq, _ClusterQueueResType, map[string]string{"acceleratable": "false"})
	cli := buildInstanceTypeClient(it, cq)

	// Deleting an InstanceType with a finalizer stamps its deletion timestamp.
	require.NoError(t, cli.Delete(context.Background(), it))

	// First reconcile deletes the queue; the second finds it gone and releases the finalizer.
	reconcileInstanceTypeN(t, cli, name, 2)

	_, err := getClusterQueue(t, cli, name)
	assert.Truef(t, kerrors.IsNotFound(err), "backing queue must be deleted, got err=%v", err)
	err = cli.Get(context.Background(), ctrlcli.ObjectKey{Name: name}, new(workercore.InstanceType))
	assert.True(t, kerrors.IsNotFound(err), "instance type released once the queue is gone")
}

// TestInstanceTypeReconciler_TeardownWaitsForQueueRemoval pins that while the backing queue is
// still terminating (held by a finalizer — as Kueue holds it while draining), the InstanceType's
// own finalizer keeps holding it: the teardown requests the delete once and waits.
func TestInstanceTypeReconciler_TeardownWaitsForQueueRemoval(t *testing.T) {
	key := "generic"
	name := nodeQueueName(key)
	it := &workercore.InstanceType{
		ObjectMeta: meta.ObjectMeta{
			Name:       name,
			Finalizers: []string{systemmeta.LockedResourceFinalizer},
		},
	}
	// A finalizer on the queue simulates Kueue holding it (draining) after our delete request,
	// so it lingers as terminating rather than vanishing.
	cq := &kueue.ClusterQueue{
		ObjectMeta: meta.ObjectMeta{Name: name, Finalizers: []string{"kueue.x-k8s.io/resource-in-use"}},
	}
	systemmeta.NoteResource(cq, _ClusterQueueResType, map[string]string{"acceleratable": "false"})
	cli := buildInstanceTypeClient(it, cq)
	require.NoError(t, cli.Delete(context.Background(), it))

	reconcileInstanceTypeN(t, cli, name, 3)

	gotCQ, err := getClusterQueue(t, cli, name)
	require.NoError(t, err, "queue held by its finalizer must not vanish")
	assert.NotNil(t, gotCQ.DeletionTimestamp, "teardown requested the queue's deletion")
	require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKey{Name: name}, new(workercore.InstanceType)),
		"instance type held until the queue is gone")
}

// TestInstanceTypeReconciler_EnqueuesInstanceTypesFromDevices pins that a Devices change enqueues
// every InstanceType whose pool the node serves, resolved by the schedule labels the Default
// webhook stamps (feature key + os/arch) rather than by name — so admin-named types are found, a
// node serving both its CPU and device pool enqueues both, and a mismatched os/arch is excluded.
func TestInstanceTypeReconciler_EnqueuesInstanceTypesFromDevices(t *testing.T) {
	cpuIT := &workercore.InstanceType{ObjectMeta: meta.ObjectMeta{Name: "admin-cpu", Labels: map[string]string{
		featureKeyLabel(false, "generic"): "true",
		core.LabelOSStable:                "linux",
		core.LabelArchStable:              "amd64",
	}}}
	gpuIT := &workercore.InstanceType{ObjectMeta: meta.ObjectMeta{Name: "admin-gpu", Labels: map[string]string{
		featureKeyLabel(true, "nvidia-a10g"): "true",
		core.LabelOSStable:                   "linux",
		core.LabelArchStable:                 "amd64",
	}}}
	// Same general group but a different arch: must not be enqueued for a linux/amd64 node.
	otherIT := &workercore.InstanceType{ObjectMeta: meta.ObjectMeta{Name: "other-arch", Labels: map[string]string{
		featureKeyLabel(false, "generic"): "true",
		core.LabelOSStable:                "linux",
		core.LabelArchStable:              "arm64",
	}}}
	cli := buildInstanceTypeClient(cpuIT, gpuIT, otherIT)
	r := &InstanceTypeReconciler{Client: cli, APIReader: cli}

	// A GPU node's Devices carries both feature keys (it serves both pools) plus os/arch + managed.
	devices := &workercore.Devices{ObjectMeta: meta.ObjectMeta{Name: "node-g", Labels: map[string]string{
		systemname.ManagedLabelKey:           "true",
		featureKeyLabel(false, "generic"):    "true",
		featureKeyLabel(true, "nvidia-a10g"): "true",
		core.LabelOSStable:                   "linux",
		core.LabelArchStable:                 "amd64",
	}}}

	reqs := r.enqueueInstanceTypeWhenDevicesChanged(context.Background(), devices)

	names := make([]string, 0, len(reqs))
	for _, req := range reqs {
		names = append(names, req.Name)
	}
	assert.ElementsMatch(t, []string{"admin-cpu", "admin-gpu"}, names,
		"both pools the node serves are enqueued by label; the arm64 type is excluded")
}

// TestInstanceTypeReconciler_SyncInactive pins the Inactive<->StopPolicy truth table: the forward
// direction drives the Hold<->None pair from Spec.Inactive, the one-way mirror backfills
// Inactive=true for a stopped queue, a HoldAndDrain (owned by the NodeQueueReconciler) is never
// downgraded to Hold, and every row converges to a state that reconciles without further writes.
// A queue without resource groups is never released to None: clearing Inactive there hands the Hold
// to the NodeQueueReconciler instead.
func TestInstanceTypeReconciler_SyncInactive(t *testing.T) {
	cases := []struct {
		name string

		startPolicy kueue.StopPolicy
		inactive    bool
		migrating   bool
		marked      bool
		empty       bool

		wantPolicy   kueue.StopPolicy
		wantInactive bool
		wantMarked   bool
	}{
		{"active stays active", kueue.None, false, false, false, false, kueue.None, false, false},
		{"inactive holds the active queue", kueue.None, true, false, false, false, kueue.Hold, true, false},
		{"held inactive is stable", kueue.Hold, true, false, false, false, kueue.Hold, true, false},
		{"cleared inactive releases the hold", kueue.Hold, false, false, false, false, kueue.None, false, false},
		{"draining inactive is not downgraded", kueue.HoldAndDrain, true, false, false, false, kueue.HoldAndDrain, true, false},
		{"draining backfills inactive (drain wins)", kueue.HoldAndDrain, false, false, false, false, kueue.HoldAndDrain, true, false},
		{"topology migration does not backfill inactive", kueue.HoldAndDrain, false, true, false, false, kueue.HoldAndDrain, false, false},
		{"marked hold is neither released nor mirrored", kueue.Hold, false, false, true, true, kueue.Hold, false, true},
		{"marked hold under inactive is left alone", kueue.Hold, true, false, true, true, kueue.Hold, true, true},
		{"cleared inactive hands an empty queue's hold over", kueue.Hold, false, false, false, true, kueue.Hold, false, true},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			key := "nvidia-a10g"
			name := nodeQueueName(key)
			it := &workercore.InstanceType{
				ObjectMeta: meta.ObjectMeta{Name: name, Finalizers: []string{systemmeta.LockedResourceFinalizer}},
				Spec: workercore.InstanceTypeSpec{
					AcceleratorGroup: key,
					Acceleratable:    true,
					OS:               "linux",
					Arch:             "amd64",
					Inactive:         c.inactive,
					UnitResources:    workercore.InstanceTypeUnitResources{CPU: "1", RAM: "2Gi"},
					LocalStorage:     "100Gi",
				},
			}
			cq := newInstanceTypeQueue(key, true)
			if !c.empty {
				cq = newInstanceTypeQueue(key, true, cpuResourceGroup("gpustack-nvidia-a10g-linux-amd64-1d", 4))
			}
			cq.Spec.StopPolicy = ptr.To(c.startPolicy)
			if cq.Annotations == nil {
				cq.Annotations = make(map[string]string)
			}
			if c.migrating {
				cq.Annotations[_TASQueueMigrationPhaseAnnotation] = _TASQueueMigrationPhaseDraining
			}
			if c.marked {
				cq.Annotations[_TASQueueEmptyPlanHoldAnnotation] = "true"
			}
			cli := buildInstanceTypeClient(it, cq)

			// Converge.
			reconcileInstanceTypeN(t, cli, name, 4)

			gotCQ, err := getClusterQueue(t, cli, name)
			require.NoError(t, err)
			require.NotNil(t, gotCQ.Spec.StopPolicy)
			assert.Equal(t, c.wantPolicy, *gotCQ.Spec.StopPolicy, "converged StopPolicy")
			assert.Equal(t, c.wantInactive, getInstanceType(t, cli, name).Spec.Inactive, "converged Inactive")
			assert.Equal(t, c.wantMarked, gotCQ.Annotations[_TASQueueEmptyPlanHoldAnnotation] != "", "converged marker")

			// Stable: once converged, further reconciles write nothing (no oscillation).
			cqRV := gotCQ.ResourceVersion
			itRV := getInstanceType(t, cli, name).ResourceVersion
			reconcileInstanceTypeN(t, cli, name, 2)
			stableCQ, err := getClusterQueue(t, cli, name)
			require.NoError(t, err)
			assert.Equal(t, cqRV, stableCQ.ResourceVersion, "StopPolicy stable (no write)")
			assert.Equal(t, itRV, getInstanceType(t, cli, name).ResourceVersion, "Inactive stable (no write)")
		})
	}
}

// TestInstanceTypeReconciler_SyncInactiveRecordsIntoTheMigration pins that an admin's Inactive
// change made while NodeQueue holds the queue in a flavor migration lands on the stop policy the
// migration restores, not on the live one. A queue emptied by its pool stays in the migration until
// a flavor returns, and restoring the policy saved before the change would admit onto a type the
// admin has since marked Inactive, or keep holding one the admin has since cleared.
func TestInstanceTypeReconciler_SyncInactiveRecordsIntoTheMigration(t *testing.T) {
	cases := []struct {
		name      string
		inactive  bool
		saved     string
		wantSaved string
	}{
		{name: "inactive set over a saved None", inactive: true, saved: string(kueue.None), wantSaved: string(kueue.Hold)},
		{name: "inactive set over a saved unset", inactive: true, saved: _TASQueueMigrationStopPolicyUnset, wantSaved: string(kueue.Hold)},
		{name: "inactive cleared over a saved Hold", inactive: false, saved: string(kueue.Hold), wantSaved: string(kueue.None)},
		{name: "an agreeing saved policy is kept", inactive: false, saved: string(kueue.None), wantSaved: string(kueue.None)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			key := "nvidia-a10g"
			name := nodeQueueName(key)
			it := &workercore.InstanceType{
				ObjectMeta: meta.ObjectMeta{Name: name, Finalizers: []string{systemmeta.LockedResourceFinalizer}},
				Spec: workercore.InstanceTypeSpec{
					AcceleratorGroup: key,
					Acceleratable:    true,
					OS:               "linux",
					Arch:             "amd64",
					Inactive:         c.inactive,
					UnitResources:    workercore.InstanceTypeUnitResources{CPU: "1", RAM: "2Gi"},
					LocalStorage:     "100Gi",
				},
			}
			// The shape a pool that lost every flavor leaves: emptied, held, still migrating.
			cq := newInstanceTypeQueue(key, true)
			cq.Spec.StopPolicy = ptr.To(kueue.HoldAndDrain)
			cq.Annotations = map[string]string{
				_TASQueueMigrationPhaseAnnotation:      _TASQueueMigrationPhaseSwitched,
				_TASQueueMigrationStopPolicyAnnotation: c.saved,
			}
			cli := buildInstanceTypeClient(it, cq)

			reconcileInstanceTypeN(t, cli, name, 4)

			gotCQ, err := getClusterQueue(t, cli, name)
			require.NoError(t, err)
			assert.Equal(t, c.wantSaved, gotCQ.Annotations[_TASQueueMigrationStopPolicyAnnotation])
			assert.Equal(t, kueue.HoldAndDrain, ptr.Deref(gotCQ.Spec.StopPolicy, kueue.None),
				"the migration keeps owning the live stop policy")
			assert.Equal(t, c.inactive, getInstanceType(t, cli, name).Spec.Inactive,
				"the migration's hold is not mirrored into Inactive")

			rv := gotCQ.ResourceVersion
			reconcileInstanceTypeN(t, cli, name, 2)
			stable, err := getClusterQueue(t, cli, name)
			require.NoError(t, err)
			assert.Equal(t, rv, stable.ResourceVersion, "stable (no write)")
		})
	}
}

// --- shared ResourceFlavor fixtures (the pool the reconciler aggregates) ---

// flavorOpt mutates the notes a test ResourceFlavor carries, so a fixture can be
// flipped accelerated or given a specific unit spec.
type flavorOpt func(notes map[string]string)

func accelerated(manufacturer string) flavorOpt {
	return func(notes map[string]string) {
		notes["acceleratable"] = "true"
		notes["manufacturer"] = manufacturer
	}
}

// withNotes overlays additional flavor notes (product/family/memory/cores/cpuDetail), so a
// fixture can carry the descriptor the reconciler folds into Status.Detail.
func withNotes(kv map[string]string) flavorOpt {
	return func(notes map[string]string) {
		for k, v := range kv {
			notes[k] = v
		}
	}
}

// withGeneralKey stamps the general.<gKey>=true selector label an accelerated flavor also carries
// (so an aware generic pool can be excluded from it) — without a .capacity sibling, mirroring the
// real NodeFlavorReconciler. It is applied by newNodesFlavor after the labels are built.
func withGeneralKey(gKey string) flavorOpt {
	return func(notes map[string]string) {
		notes["_generalKey"] = gKey
	}
}

// newNodesFlavor builds a "nodes" ResourceFlavor carrying the schedule labels the
// reconciler reads (the feature key, the generic-vs-accelerated boolean, kubernetes.io/os|arch,
// and the key's .count/.capacity siblings) and the per-flavor notes. The device ("d") suffix is
// used when accelerated.
func newNodesFlavor(name, key string, count, capacity int64, opts ...flavorOpt) *kueue.ResourceFlavor {
	notes := map[string]string{
		"acceleratable": "false",
		"manufacturer":  "generic",
		"product":       "",
		"family":        "",
		"memory":        "",
	}
	for _, o := range opts {
		o(notes)
	}
	acceleratable := notes["acceleratable"] == "true"
	keyLabel := featureKeyLabel(acceleratable, key)
	labels := map[string]string{
		keyLabel:                                      "true",
		nodefeature.NodeAcceleratableLabelKey:         notes["acceleratable"],
		core.LabelOSStable:                            "linux",
		core.LabelArchStable:                          "amd64",
		keyLabel + _ResourceFlavorCountLabelSuffix:    itoa(count),
		keyLabel + _ResourceFlavorCapacityLabelSuffix: itoa(capacity),
	}
	// An accelerated flavor also carries the general.<gKey> selector label (no .capacity sibling);
	// withGeneralKey requests it via a sentinel note that never reaches the stored notes.
	if gk := notes["_generalKey"]; gk != "" {
		labels[nodefeature.GeneralFeatureLabelPrefix+gk] = "true"
		delete(notes, "_generalKey")
	}
	rf := &kueue.ResourceFlavor{
		ObjectMeta: meta.ObjectMeta{Name: name, Labels: labels},
	}
	systemmeta.NoteResource(rf, _ResourceFlavorResType, notes)
	return rf
}

// nodeQueueName is the pool (ClusterQueue / InstanceType) name a flavor with the given key feeds
// when CPU-manufacturer awareness is off (the unit binary default): a generic CPU pool collapses
// under "generic" and an accelerated pool under its accelerator key, both named
// "gpustack--${key}-linux-amd64".
func nodeQueueName(key string) string {
	return fmt.Sprintf("gpustack--%s-linux-amd64", key)
}

func getClusterQueue(t *testing.T, cli ctrlcli.Client, name string) (*kueue.ClusterQueue, error) {
	t.Helper()
	cq := new(kueue.ClusterQueue)
	err := cli.Get(context.Background(), ctrlcli.ObjectKey{Name: name}, cq)
	return cq, err
}

func getInstanceType(t *testing.T, cli ctrlcli.Client, name string) *workercore.InstanceType {
	t.Helper()
	it := new(workercore.InstanceType)
	require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKey{Name: name}, it))
	return it
}

// setNodeDevicesLedger replaces a Devices object's per-card ledger, simulating a pod
// alloc/free below the reconciler.
func setNodeDevicesLedger(t *testing.T, cli ctrlcli.Client, node string, cards []workercore.AcceleratorAllocation) {
	t.Helper()
	dev := new(workercore.Devices)
	require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKey{Name: node}, dev))
	dev.Status = nodeDevices(node, dev.Labels, cards...).Status
	require.NoError(t, cli.Update(context.Background(), dev))
}

// enableInstanceTypeDerivedFromNode writes the delegated settings Secret into the
// shared loopback client so InstanceTypeDerivedFromNode resolves to true (it gates the
// reconciler's derived authoring + queue isolation). The setting value caches for 30s
// once read successfully, so this is one-way within a test binary: once any test
// enables it the value stays true.
func enableInstanceTypeDerivedFromNode(t *testing.T) {
	t.Helper()
	settingtest.MergeDelegatedSettings(t, map[string]string{"instance-type-derived-from-node": "true"})
	require.True(t, settings.InstanceTypeDerivedFromNode.ShouldValueBool(context.Background()),
		"setting must read true after enabling")
}

// TestInstanceTypeReconciler_AlignsClusterQueue pins the InstanceType-owned metadata of a
// derived pool's backing ClusterQueue: it is isolated (empty cohort) and held for the
// NodeQueueReconciler to lift — but the InstanceTypeReconciler never fills the resource groups (the
// NodeQueueReconciler owns the quota) and never writes the unit spec as a queue note.
func TestInstanceTypeReconciler_AlignsClusterQueue(t *testing.T) {
	cases := []struct {
		name          string
		key           string
		acceleratable bool
	}{
		{name: "cpu-only pool", key: "generic"},
		{name: "accelerated pool", key: "nvidia-a10g", acceleratable: true},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			name := nodeQueueName(c.key)
			spec := workercore.InstanceTypeSpec{
				Acceleratable: c.acceleratable,
				OS:            "linux",
				Arch:          "amd64",
				UnitResources: workercore.InstanceTypeUnitResources{CPU: "1", RAM: "2Gi"},
				LocalStorage:  "100Gi",
			}
			if c.acceleratable {
				spec.AcceleratorGroup = c.key
			} else {
				spec.GeneralGroup = c.key
			}
			it := &workercore.InstanceType{
				ObjectMeta: meta.ObjectMeta{Name: name},
				Spec:       spec,
			}
			cli := buildInstanceTypeClient(it)

			// Reconcile creates + isolates the backing CQ from the InstanceType spec identity.
			reconcileInstanceTypeN(t, cli, name, 4)

			cq, err := getClusterQueue(t, cli, name)
			require.NoError(t, err)

			// Isolation + held state.
			assert.Empty(t, cq.Spec.CohortName, "cohortName empty (isolated)")
			require.NotNil(t, cq.Spec.StopPolicy)
			assert.Equal(t, kueue.Hold, *cq.Spec.StopPolicy, "held until the NodeQueueReconciler fills it")
			assert.Equal(t, "true", cq.Annotations[_TASQueueEmptyPlanHoldAnnotation])

			// The InstanceTypeReconciler does not fill the quota — the NodeQueueReconciler does.
			assert.Empty(t, cq.Spec.ResourceGroups, "no resource groups (the NodeQueueReconciler owns the quota)")

			// The unit spec is never a queue note (it lives on the InstanceType).
			resType, notes := systemmeta.DescribeResource(cq)
			assert.Equal(t, _ClusterQueueResType, resType, "resType")
			for _, k := range []string{"unitCPU", "unitRAM", "localStorage"} {
				assert.NotContainsf(t, notes, k, "unit spec is not a queue note (%q)", k)
			}
		})
	}
}

// nodeDevicesRuntime builds a single-node Devices whose SPEC ledger declares accelerator groups.
//
// The runtime version lives on the spec side, which is the side the detail aggregation reads. The
// status side carries the allocation ledger and has no version field at all, so a fixture built
// with nodeDevices cannot exercise this.
func nodeDevicesRuntime(name string, groups ...workercore.DevicesGroup) workercore.Devices {
	return workercore.Devices{
		ObjectMeta: meta.ObjectMeta{Name: name},
		Spec:       workercore.DevicesSpec{Groups: groups},
	}
}

// runtimeGroup is one accelerator group reporting a runtime version.
func runtimeGroup(manufacturer, id, version string) workercore.DevicesGroup {
	return workercore.DevicesGroup{Manufacturer: manufacturer, ID: id, RuntimeVersion: version}
}

func TestPoolAcceleratorRuntimeVersions(t *testing.T) {
	const key = "nvidia-a10g"

	testCases := []struct {
		name    string
		devices []workercore.Devices
		want    []string
		why     string
	}{
		{
			name: "one node reports its version",
			devices: []workercore.Devices{
				nodeDevicesRuntime("a", runtimeGroup(nodefeature.ManufacturerNVIDIA, "a10g", "12.9")),
			},
			want: []string{"12.9"},
		},
		{
			name: "the lowest across nodes, whatever the iteration order",
			devices: []workercore.Devices{
				nodeDevicesRuntime("a", runtimeGroup(nodefeature.ManufacturerNVIDIA, "a10g", "12.9")),
				nodeDevicesRuntime("b", runtimeGroup(nodefeature.ManufacturerNVIDIA, "a10g", "12.4")),
				nodeDevicesRuntime("c", runtimeGroup(nodefeature.ManufacturerNVIDIA, "a10g", "13.0")),
			},
			want: []string{"12.4", "12.9", "13.0"},
			why:  "the minimum is the only version whose image every node in the pool can run",
		},
		{
			// THE CASE THAT DISTINGUISHES NUMERIC FROM LEXICAL COMPARISON, on the major part.
			// A string comparison answers "12.9" here, because '1' sorts before '9'. Every case
			// above passes with either implementation, which is why this one has to exist.
			name: "a single-digit major is lower than a double-digit major",
			devices: []workercore.Devices{
				nodeDevicesRuntime("a", runtimeGroup(nodefeature.ManufacturerNVIDIA, "a10g", "12.9")),
				nodeDevicesRuntime("b", runtimeGroup(nodefeature.ManufacturerNVIDIA, "a10g", "9.0")),
			},
			want: []string{"9.0", "12.9"},
			why:  "9.0 is the older runtime, and it sorts AFTER 12.9 lexically",
		},
		{
			// The same distinction on the minor part: "12.10" sorts before "12.9" lexically.
			name: "a two-digit minor is higher than a one-digit minor",
			devices: []workercore.Devices{
				nodeDevicesRuntime("a", runtimeGroup(nodefeature.ManufacturerNVIDIA, "a10g", "12.10")),
				nodeDevicesRuntime("b", runtimeGroup(nodefeature.ManufacturerNVIDIA, "a10g", "12.9")),
			},
			want: []string{"12.9", "12.10"},
			why:  "minor 9 is older than minor 10, and sorts after it lexically",
		},
		{
			name: "a version with no minor part reads as minor zero",
			devices: []workercore.Devices{
				nodeDevicesRuntime("a", runtimeGroup(nodefeature.ManufacturerNVIDIA, "a10g", "9.1")),
				nodeDevicesRuntime("b", runtimeGroup(nodefeature.ManufacturerNVIDIA, "a10g", "9")),
			},
			want: []string{"9", "9.1"},
			why:  "NormalizeVersion passes a version with no minor part through unchanged",
		},
		{
			name: "another group's version is not this pool's",
			devices: []workercore.Devices{
				nodeDevicesRuntime("a",
					runtimeGroup(nodefeature.ManufacturerNVIDIA, "a10g", "12.9"),
					runtimeGroup(nodefeature.ManufacturerNVIDIA, "l4", "11.0")),
			},
			want: []string{"12.9"},
			why:  "the l4 group backs a different InstanceType",
		},
		{
			name: "the same group ID under a different manufacturer is a different group",
			devices: []workercore.Devices{
				nodeDevicesRuntime("a",
					runtimeGroup(nodefeature.ManufacturerAMD, "a10g", "6.4"),
					runtimeGroup(nodefeature.ManufacturerNVIDIA, "a10g", "12.9")),
			},
			want: []string{"12.9"},
			why:  "ConstructGroupID strips the vendor prefix, so a bare ID can collide across vendors",
		},
		{
			name: "a matching group reporting no version contributes nothing",
			devices: []workercore.Devices{
				nodeDevicesRuntime("a", runtimeGroup(nodefeature.ManufacturerNVIDIA, "a10g", "")),
				nodeDevicesRuntime("b", runtimeGroup(nodefeature.ManufacturerNVIDIA, "a10g", "12.9")),
			},
			want: []string{"12.9"},
			why:  "an unreported version is an absence, not a lower bound of zero",
		},
		{
			// THE SAME CLAIM WITH THE ORDER REVERSED, and only this direction tests it. With the
			// unreported version first, the accumulator is still at its empty sentinel when the
			// blank arrives, so dropping the skip changes nothing and the case above passes either
			// way. With it last, a dropped skip parses "" as (0,0), finds it lower than 12.9, and
			// overwrites a real answer with an absence.
			name: "an unreported version arriving last does not overwrite a real one",
			devices: []workercore.Devices{
				nodeDevicesRuntime("a", runtimeGroup(nodefeature.ManufacturerNVIDIA, "a10g", "12.9")),
				nodeDevicesRuntime("b", runtimeGroup(nodefeature.ManufacturerNVIDIA, "a10g", "")),
			},
			want: []string{"12.9"},
			why:  "the empty accumulator doubles as the sentinel, so this claim is order-sensitive",
		},
		{
			// A NON-VERSION IS NOT A VERSION PRESENT, and this is the case that separates the two
			// readings folded into "a segment that does not parse counts as zero". A missing MINOR
			// really is zero -- "9" is 9.0. A major that does not parse is not a low version, and
			// treating it as 0.0 would sort it first, publish it as the pool-wide minimum, and let
			// de-duplication return a single entry: garbage wearing the shape of agreement.
			name: "a version that does not parse is dropped, not read as zero",
			devices: []workercore.Devices{
				nodeDevicesRuntime("a", runtimeGroup(nodefeature.ManufacturerNVIDIA, "a10g", "N/A")),
				nodeDevicesRuntime("b", runtimeGroup(nodefeature.ManufacturerNVIDIA, "a10g", "12.9")),
			},
			want: []string{"12.9"},
			why:  "nothing upstream guarantees the shape: NormalizeVersion passes it through unchanged",
		},
		{
			// The reversed order, for the reason the blank pair above gives: with the good version
			// first, a dropped filter is what overwrites a real answer with a non-answer.
			name: "a version that does not parse arriving last does not become the minimum",
			devices: []workercore.Devices{
				nodeDevicesRuntime("a", runtimeGroup(nodefeature.ManufacturerNVIDIA, "a10g", "12.9")),
				nodeDevicesRuntime("b", runtimeGroup(nodefeature.ManufacturerNVIDIA, "a10g", "12.x")),
			},
			want: []string{"12.9"},
			why:  "a partly-numeric string is the dangerous shape: it looks like a version",
		},
		{
			name: "no matching group observes nothing",
			devices: []workercore.Devices{
				nodeDevicesRuntime("a", runtimeGroup(nodefeature.ManufacturerNVIDIA, "l4", "12.9")),
			},
			want: nil,
			why:  "empty is distinct from a pool that agrees on a version, and must not be defaulted",
		},
		{
			name:    "no devices at all",
			devices: nil,
			want:    nil,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			got := poolAcceleratorRuntimeVersions(tc.devices, key)
			assert.Equal(t, tc.want, got, tc.why)
			// The first element has to be the minimum, because the published single value IS this
			// element. Asserting the ordering as a property covers every case at once, including
			// the ones whose expectation above happens to be a single entry.
			assert.True(t, slices.IsSortedFunc(got, compareRuntimeVersions),
				"the list must be ascending: its first element is what gets published as the version")
		})
	}
}

// TestInstanceTypeReconciler_ExpectedWriteFailuresAreQuiet pins how a reconcile ends when the
// InstanceType changed or was deleted after it was read. Neither is logged as an error or returned.
// A conflict requeues: the predicate drops status-only and metadata-only updates, so the change
// behind the conflict may deliver no event. Any other failure is still returned and logged, and the
// next reconcile writes the status in every case.
func TestInstanceTypeReconciler_ExpectedWriteFailuresAreQuiet(t *testing.T) {
	gr := schema.GroupResource{Group: workercore.GroupVersion.Group, Resource: "instancetypes"}
	name := nodeQueueName("generic")
	testCases := []struct {
		name       string
		deleting   bool
		err        error
		want       ctrlreconcile.Result
		wantErr    bool
		wantLogged int
	}{
		{
			name: "a conflicting status update requeues quietly",
			err:  kerrors.NewConflict(gr, name, fmt.Errorf("the object has been modified")),
			want: _requeueAfterConflict,
		},
		{
			name: "a status update on a deleted instance type ends quietly",
			err:  kerrors.NewNotFound(gr, name),
		},
		{
			name:     "a conflicting status update while terminating requeues quietly",
			deleting: true,
			err:      kerrors.NewConflict(gr, name, fmt.Errorf("the object has been modified")),
			want:     _requeueAfterConflict,
		},
		{
			name:       "any other status update failure is returned and logged",
			err:        kerrors.NewInternalError(fmt.Errorf("etcd unavailable")),
			wantErr:    true,
			wantLogged: 1,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			it := &workercore.InstanceType{
				ObjectMeta: meta.ObjectMeta{Name: name},
				Spec: workercore.InstanceTypeSpec{
					GeneralGroup:  "generic",
					OS:            "linux",
					Arch:          "amd64",
					UnitResources: workercore.InstanceTypeUnitResources{CPU: "1", RAM: "8Gi"},
					LocalStorage:  "64Gi",
				},
			}
			objs := []ctrlcli.Object{it}
			if tc.deleting {
				systemmeta.Lock(it)
				it.DeletionTimestamp = ptr.To(meta.Now())
				objs = append(objs, &kueue.ClusterQueue{ObjectMeta: meta.ObjectMeta{Name: name}})
			}
			var injected bool
			fail := failOnce(tc.err)
			cli := ctrlinterceptor.NewClient(buildInstanceTypeClient(objs...).(ctrlcli.WithWatch), ctrlinterceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, c ctrlcli.Client, sub string, obj ctrlcli.Object, opts ...ctrlcli.SubResourceUpdateOption) error {
					if _, ok := obj.(*workercore.InstanceType); ok {
						if err := fail(); err != nil {
							injected = true
							return err
						}
					}
					return c.SubResource(sub).Update(ctx, obj, opts...)
				},
			})
			r := &InstanceTypeReconciler{Client: cli, APIReader: cli}
			req := ctrlreconcile.Request{NamespacedName: ctrlcli.ObjectKey{Name: name}}

			out := reconcileUntilInjected(t, r, req, &injected)
			if tc.wantErr {
				assert.Error(t, out.err)
			} else {
				assert.NoError(t, out.err)
			}
			assert.Equal(t, tc.want, out.res)
			assert.Equal(t, tc.wantLogged, out.logged, "error log lines")

			// The next reconcile, which the requeue or the returned error triggers, writes it.
			_, err := r.Reconcile(context.Background(), req)
			require.NoError(t, err)
			assert.Equal(t, nodefeature.FormatLocalQueueName(name), getInstanceType(t, cli, name).Status.Entrance)
		})
	}
}

// TestInstanceTypeReconciler_ExpectedStopPolicySyncFailuresAreQuiet pins the same rule for the write
// that converges the Inactive flag onto the backing ClusterQueue's StopPolicy. The write may be to
// the queue or to the InstanceType's spec, and the change behind a conflict on the InstanceType may
// be one the predicate drops, so a conflict requeues. The fixture is an Inactive type over an active
// queue, and the next reconcile holds the queue in every case.
func TestInstanceTypeReconciler_ExpectedStopPolicySyncFailuresAreQuiet(t *testing.T) {
	gr := schema.GroupResource{Group: kueue.SchemeGroupVersion.Group, Resource: "clusterqueues"}
	key := "nvidia-a10g"
	name := nodeQueueName(key)
	testCases := []struct {
		name       string
		err        error
		want       ctrlreconcile.Result
		wantErr    bool
		wantLogged int
	}{
		{
			name: "a conflicting queue update requeues quietly",
			err:  kerrors.NewConflict(gr, name, fmt.Errorf("the object has been modified")),
			want: _requeueAfterConflict,
		},
		{
			name: "an update on a deleted queue ends quietly",
			err:  kerrors.NewNotFound(gr, name),
		},
		{
			name:       "any other queue update failure is returned and logged",
			err:        kerrors.NewInternalError(fmt.Errorf("etcd unavailable")),
			wantErr:    true,
			wantLogged: 1,
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			it := &workercore.InstanceType{
				ObjectMeta: meta.ObjectMeta{Name: name, Finalizers: []string{systemmeta.LockedResourceFinalizer}},
				Spec: workercore.InstanceTypeSpec{
					AcceleratorGroup: key,
					Acceleratable:    true,
					OS:               "linux",
					Arch:             "amd64",
					Inactive:         true,
					UnitResources:    workercore.InstanceTypeUnitResources{CPU: "1", RAM: "2Gi"},
					LocalStorage:     "100Gi",
				},
			}
			cq := newInstanceTypeQueue(key, true, cpuResourceGroup("gpustack-nvidia-a10g-linux-amd64-1d", 4))
			cq.Spec.StopPolicy = ptr.To(kueue.None)

			var injected bool
			fail := failOnce(tc.err)
			cli := ctrlinterceptor.NewClient(buildInstanceTypeClient(it, cq).(ctrlcli.WithWatch), ctrlinterceptor.Funcs{
				Update: func(ctx context.Context, c ctrlcli.WithWatch, obj ctrlcli.Object, opts ...ctrlcli.UpdateOption) error {
					if q, ok := obj.(*kueue.ClusterQueue); ok && ptr.Deref(q.Spec.StopPolicy, kueue.None) == kueue.Hold {
						if err := fail(); err != nil {
							injected = true
							return err
						}
					}
					return c.Update(ctx, obj, opts...)
				},
			})
			r := &InstanceTypeReconciler{Client: cli, APIReader: cli}
			req := ctrlreconcile.Request{NamespacedName: ctrlcli.ObjectKey{Name: name}}

			out := reconcileUntilInjected(t, r, req, &injected)
			if tc.wantErr {
				assert.Error(t, out.err)
			} else {
				assert.NoError(t, out.err)
			}
			assert.Equal(t, tc.want, out.res)
			assert.Equal(t, tc.wantLogged, out.logged, "error log lines")

			// The next reconcile, which the requeue or the returned error triggers, writes it.
			_, err := r.Reconcile(context.Background(), req)
			require.NoError(t, err)
			gotCQ, err := getClusterQueue(t, cli, name)
			require.NoError(t, err)
			assert.Equal(t, kueue.Hold, ptr.Deref(gotCQ.Spec.StopPolicy, kueue.None))
		})
	}
}

func TestTeardownInstanceType_APIReaderFallbackPreservesSharedClusterQueue(t *testing.T) {
	const (
		key  = "nvidia-a10g"
		name = "gpustack--nvidia-a10g-linux-amd64"
	)
	now := meta.Now()
	deletingIT := &workercore.InstanceType{
		ObjectMeta: meta.ObjectMeta{
			Name:              name,
			Finalizers:        []string{systemmeta.LockedResourceFinalizer},
			DeletionTimestamp: &now,
		},
		Spec: workercore.InstanceTypeSpec{
			AcceleratorGroup: key,
			Acceleratable:    true,
			OS:               "linux",
			Arch:             "amd64",
			UnitResources:    workercore.InstanceTypeUnitResources{CPU: "1", RAM: "2Gi"},
			LocalStorage:     "100Gi",
		},
	}
	siblingAT := &workercore.AcceleratorType{
		ObjectMeta: meta.ObjectMeta{Name: name},
		Spec: workercore.AcceleratorTypeSpec{
			AcceleratorGroup: key,
			OS:               "linux",
			Arch:             "amd64",
		},
	}
	cq := newInstanceTypeQueue(key, true, cpuResourceGroup("gpustack-nvidia-a10g-linux-amd64-1d", 4))
	cq.Spec.StopPolicy = ptr.To(kueue.None)

	// Stale informer cache lacks siblingAT; live APIReader sees siblingAT.
	staleCache := buildInstanceTypeClient(deletingIT, cq)
	liveReader := buildInstanceTypeClient(deletingIT, siblingAT, cq)
	r := &InstanceTypeReconciler{Client: staleCache, APIReader: liveReader}

	_, err := r.Reconcile(context.Background(), ctrlreconcile.Request{NamespacedName: ctrlcli.ObjectKey{Name: name}})
	require.NoError(t, err)

	gotCQ, err := getClusterQueue(t, staleCache, name)
	require.NoError(t, err, "shared ClusterQueue must not be deleted when APIReader sees an active sibling AcceleratorType")
	assert.Nil(t, gotCQ.DeletionTimestamp)
	assert.Equal(t, kueue.None, ptr.Deref(gotCQ.Spec.StopPolicy, kueue.None))
}

func TestClusterQueueUpdateAffectsAcceleratorType(t *testing.T) {
	activeCQ := func(admitted int32) *kueue.ClusterQueue {
		cq := newInstanceTypeQueue("nvidia-a10g", true, cpuResourceGroup("gpustack-nvidia-a10g-linux-amd64-1d", 4))
		cq.Generation = 2
		cq.Spec.StopPolicy = ptr.To(kueue.None)
		cq.Status.AdmittedWorkloads = admitted
		cq.Status.Conditions = []meta.Condition{{
			Type: kueue.ClusterQueueActive, Status: meta.ConditionTrue, Reason: "Ready", Message: "Can admit new workloads",
		}}
		return cq
	}

	cases := []struct {
		name string
		old  *kueue.ClusterQueue
		new  *kueue.ClusterQueue
		want bool
	}{
		{
			name: "steady-state workload reservation status churn is ignored",
			old:  activeCQ(1),
			new:  activeCQ(2),
			want: false,
		},
		{
			name: "Active condition transition triggers status refresh",
			old:  activeCQ(0),
			new: func() *kueue.ClusterQueue {
				cq := activeCQ(0)
				cq.Status.Conditions[0].Status = meta.ConditionFalse
				cq.Status.Conditions[0].Message = "Flavor not found"
				return cq
			}(),
			want: true,
		},
		{
			name: "draining completion triggers Draining to Inactive refresh",
			old: func() *kueue.ClusterQueue {
				cq := activeCQ(1)
				cq.Spec.StopPolicy = ptr.To(kueue.HoldAndDrain)
				return cq
			}(),
			new: func() *kueue.ClusterQueue {
				cq := activeCQ(0)
				cq.Spec.StopPolicy = ptr.To(kueue.HoldAndDrain)
				return cq
			}(),
			want: true,
		},
		{
			name: "annotation update triggers reconcile",
			old:  activeCQ(0),
			new: func() *kueue.ClusterQueue {
				cq := activeCQ(0)
				cq.Annotations = map[string]string{_TASQueueMigrationPhaseAnnotation: "draining"}
				return cq
			}(),
			want: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, clusterQueueUpdateAffectsAcceleratorType(tc.old, tc.new))
		})
	}
}

func TestCPUManufacturerAwarenessToggleReapsDisplacedQueueAndRefreshesLabels(t *testing.T) {
	const (
		gKey        = "amd-epyc-7r32"
		aKey        = "nvidia-a10g"
		collapsedCQ = "gpustack--nvidia-a10g-linux-amd64"
		awareCQ     = "gpustack--amd-epyc-7r32--nvidia-a10g-linux-amd64"
	)

	t.Run("toggling awareness off moves custom types back to collapsed queue and deletes orphaned aware queue", func(t *testing.T) {
		settingtest.MergeDelegatedSettings(t, map[string]string{"instance-type-aware-cpu-manufacturer": "true"})

		it := &workercore.InstanceType{
			ObjectMeta: meta.ObjectMeta{
				Name: "custom-epyc-a10g",
				Labels: map[string]string{
					queueEntranceLabelKey: nodefeature.FormatLocalQueueName(awareCQ),
				},
			},
			Spec: workercore.InstanceTypeSpec{
				GeneralGroup:     gKey,
				AcceleratorGroup: aKey,
				Acceleratable:    true,
				OS:               "linux",
				Arch:             "amd64",
				UnitResources:    workercore.InstanceTypeUnitResources{CPU: "8", RAM: "64Gi"},
				LocalStorage:     "100Gi",
			},
		}
		at := &workercore.AcceleratorType{
			ObjectMeta: meta.ObjectMeta{
				Name: awareCQ,
				Labels: map[string]string{
					_InstanceTypeDerivedFromNodeLabel: "true",
					queueEntranceLabelKey:             nodefeature.FormatLocalQueueName(awareCQ),
				},
			},
			Spec: workercore.AcceleratorTypeSpec{
				GeneralGroup:     gKey,
				AcceleratorGroup: aKey,
				OS:               "linux",
				Arch:             "amd64",
			},
		}
		cli := buildInstanceTypeClient(it, at)
		itRec := &InstanceTypeReconciler{Client: cli, APIReader: cli}
		atRec := &AcceleratorTypeReconciler{Client: cli, APIReader: cli}

		_, err := itRec.Reconcile(context.Background(), ctrlreconcile.Request{NamespacedName: ctrlcli.ObjectKey{Name: it.Name}})
		require.NoError(t, err)
		_, err = atRec.Reconcile(context.Background(), ctrlreconcile.Request{NamespacedName: ctrlcli.ObjectKey{Name: at.Name}})
		require.NoError(t, err)
		_, err = getClusterQueue(t, cli, awareCQ)
		require.NoError(t, err)

		// Flip awareness off: both types now resolve to collapsedCQ, refresh their entrance labels,
		// keep the derived AcceleratorType alive on collapsedCQ, and reap the orphaned awareCQ.
		settingtest.MergeDelegatedSettings(t, map[string]string{"instance-type-aware-cpu-manufacturer": "false"})

		_, err = itRec.Reconcile(context.Background(), ctrlreconcile.Request{NamespacedName: ctrlcli.ObjectKey{Name: it.Name}})
		require.NoError(t, err)
		_, err = atRec.Reconcile(context.Background(), ctrlreconcile.Request{NamespacedName: ctrlcli.ObjectKey{Name: at.Name}})
		require.NoError(t, err)

		_, err = getClusterQueue(t, cli, collapsedCQ)
		require.NoError(t, err, "collapsed ClusterQueue must be created")
		_, err = getClusterQueue(t, cli, awareCQ)
		assert.True(t, kerrors.IsNotFound(err), "orphaned aware ClusterQueue must be reaped once no fronting object resolves to it")

		gotIT := new(workercore.InstanceType)
		require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKey{Name: it.Name}, gotIT))
		assert.Equal(t, nodefeature.FormatLocalQueueName(collapsedCQ), gotIT.Labels[queueEntranceLabelKey])
		assert.NotContains(t, gotIT.Labels, nodefeature.GeneralFeatureLabelPrefix+gKey)
		assert.Equal(t, nodefeature.FormatLocalQueueName(collapsedCQ), gotIT.Status.Entrance)

		gotAT := new(workercore.AcceleratorType)
		require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKey{Name: at.Name}, gotAT))
		assert.Nil(t, gotAT.DeletionTimestamp, "derived AcceleratorType moving onto a new pool queue must not be mistaken for a deleted queue")
		assert.Equal(t, nodefeature.FormatLocalQueueName(collapsedCQ), gotAT.Labels[queueEntranceLabelKey])
		assert.Equal(t, nodefeature.FormatLocalQueueName(collapsedCQ), gotAT.Status.Entrance)
	})

	t.Run("toggling awareness on keeps collapsed queue alive when a collapsed generic type still fronts it", func(t *testing.T) {
		settingtest.MergeDelegatedSettings(t, map[string]string{"instance-type-aware-cpu-manufacturer": "false"})

		collapsedDerived := &workercore.InstanceType{
			ObjectMeta: meta.ObjectMeta{Name: collapsedCQ},
			Spec: workercore.InstanceTypeSpec{
				GeneralGroup:     nodefeature.GeneralGroupGeneric,
				AcceleratorGroup: aKey,
				Acceleratable:    true,
				OS:               "linux",
				Arch:             "amd64",
				UnitResources:    workercore.InstanceTypeUnitResources{CPU: "8", RAM: "64Gi"},
				LocalStorage:     "100Gi",
			},
		}
		customEPYC := &workercore.InstanceType{
			ObjectMeta: meta.ObjectMeta{
				Name: "custom-epyc-tier",
				Labels: map[string]string{
					queueEntranceLabelKey: nodefeature.FormatLocalQueueName(collapsedCQ),
				},
			},
			Spec: workercore.InstanceTypeSpec{
				GeneralGroup:     gKey,
				AcceleratorGroup: aKey,
				Acceleratable:    true,
				OS:               "linux",
				Arch:             "amd64",
				UnitResources:    workercore.InstanceTypeUnitResources{CPU: "16", RAM: "128Gi"},
				LocalStorage:     "100Gi",
			},
		}
		cli := buildInstanceTypeClient(collapsedDerived, customEPYC)
		itRec := &InstanceTypeReconciler{Client: cli, APIReader: cli}

		_, err := itRec.Reconcile(context.Background(), ctrlreconcile.Request{NamespacedName: ctrlcli.ObjectKey{Name: collapsedDerived.Name}})
		require.NoError(t, err)
		_, err = itRec.Reconcile(context.Background(), ctrlreconcile.Request{NamespacedName: ctrlcli.ObjectKey{Name: customEPYC.Name}})
		require.NoError(t, err)

		settingtest.MergeDelegatedSettings(t, map[string]string{"instance-type-aware-cpu-manufacturer": "true"})
		t.Cleanup(func() {
			settingtest.MergeDelegatedSettings(t, map[string]string{"instance-type-aware-cpu-manufacturer": "false"})
		})

		_, err = itRec.Reconcile(context.Background(), ctrlreconcile.Request{NamespacedName: ctrlcli.ObjectKey{Name: customEPYC.Name}})
		require.NoError(t, err)

		_, err = getClusterQueue(t, cli, awareCQ)
		require.NoError(t, err, "custom EPYC tier must create the split aware ClusterQueue")
		_, err = getClusterQueue(t, cli, collapsedCQ)
		require.NoError(t, err, "collapsed ClusterQueue must remain alive while collapsedDerived still fronts it")
	})
}

func externalNodeDevices(
	name string,
	labels map[string]string,
	mode workercore.DeviceAllocatorMode,
	cards ...nodeCard,
) workercore.Devices {
	dev := nodeDevicesWithCapability(name, cards...)
	dev.Labels = labels
	for i := range dev.Spec.Groups {
		dev.Spec.Groups[i].AllocatorMode = mode
	}
	return dev
}

func TestPoolAcceleratorAllocatorMode(t *testing.T) {
	managed := externalNodeDevices("n-managed", nil, workercore.DeviceAllocatorModeManaged, unpartitionedCard(cardFree()))
	legacy := externalNodeDevices("n-legacy", nil, "", unpartitionedCard(cardFree()))
	ext := externalNodeDevices("n-ext", nil, workercore.DeviceAllocatorModeExternal, unpartitionedCard(cardFree()))
	otherGroup := externalNodeDevices("n-other", nil, workercore.DeviceAllocatorModeExternal, unpartitionedCard(cardFree()))
	otherGroup.Spec.Groups[0].ID = "h100"
	otherGroup.Status.Groups[0].ID = "h100"

	cases := []struct {
		name    string
		devices []workercore.Devices
		want    workercore.DeviceAllocatorMode
	}{
		{
			name:    "no backing devices yields empty",
			devices: nil,
			want:    "",
		},
		{
			name:    "only unrelated accelerator groups yields empty",
			devices: []workercore.Devices{otherGroup},
			want:    "",
		},
		{
			name:    "all Managed groups yield Managed",
			devices: []workercore.Devices{managed},
			want:    workercore.DeviceAllocatorModeManaged,
		},
		{
			name:    "legacy empty allocatorMode treated as Managed",
			devices: []workercore.Devices{legacy},
			want:    workercore.DeviceAllocatorModeManaged,
		},
		{
			name:    "all External groups yield External",
			devices: []workercore.Devices{ext},
			want:    workercore.DeviceAllocatorModeExternal,
		},
		{
			name:    "Managed and External groups yield Mixed",
			devices: []workercore.Devices{managed, ext},
			want:    workercore.DeviceAllocatorModeMixed,
		},
		{
			name:    "legacy empty and External groups yield Mixed",
			devices: []workercore.Devices{legacy, ext},
			want:    workercore.DeviceAllocatorModeMixed,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, poolAcceleratorAllocatorMode(c.devices, testAcceleratorKey))
		})
	}
}

func TestGetAcceleratorResources_ExternalAndMixed(t *testing.T) {
	cardUnavailable := workercore.AcceleratorAllocation{
		Mode:      workercore.DeviceAllocationModeNone,
		Remaining: 0,
	}
	partCard := catalogPartitionedCard(
		[]workercore.AcceleratorPhysicalSlicedProfile{{Name: "1g.10gb", Count: 7, MemoryMib: 10240}},
		cardPartitionedLedger(profileCount("1g.10gb", 7)),
	)

	t.Run("pure External pool populates EX and zeroes SH SL PT and SlicedDetail", func(t *testing.T) {
		extDev := externalNodeDevices("node-ext", nil, workercore.DeviceAllocatorModeExternal,
			unpartitionedCard(cardFree()),
			unpartitionedCard(cardFree()),
			unpartitionedCard(cardExclusive()),
			unpartitionedCard(cardUnavailable),
		)
		excl, shared, sliced, part := getAcceleratorResources([]workercore.Devices{extDev}, testAcceleratorKey)

		assert.Equal(t, int64(4), excl.Capacity.Value())
		assert.Equal(t, int64(2), excl.Remaining.Value())
		assert.Equal(t, int64(2), excl.OnceMaxRequest.Value())

		assert.Equal(t, int64(0), shared.Capacity.Value())
		assert.Equal(t, int64(0), shared.Remaining.Value())
		assert.Equal(t, int64(0), shared.OnceMaxRequest.Value())

		assert.Equal(t, int64(0), sliced.Capacity.Value())
		assert.Equal(t, int64(0), sliced.Remaining.Value())
		assert.Equal(t, int64(0), sliced.OnceMaxRequest.Value())

		assert.Equal(t, int64(0), part.Capacity.Value())
		assert.Equal(t, int64(0), part.Remaining.Value())
		assert.Equal(t, int64(0), part.OnceMaxRequest.Value())
		assert.Empty(t, part.AllocatedProfiles)
		assert.Empty(t, part.RemainingProfiles)

		slicedDetail := poolAcceleratorSlicedDetail([]workercore.Devices{extDev}, testAcceleratorKey)
		assert.Equal(t, workercore.AcceleratorSlicedDetail{}, slicedDetail)
	})

	t.Run("External partitioned cards are excluded from PT and SlicedDetail", func(t *testing.T) {
		extPart := externalNodeDevices("node-ext-mig", nil, workercore.DeviceAllocatorModeExternal, partCard)
		excl, shared, sliced, part := getAcceleratorResources([]workercore.Devices{extPart}, testAcceleratorKey)

		assert.Equal(t, int64(0), excl.Capacity.Value())
		assert.Equal(t, int64(0), shared.Capacity.Value())
		assert.Equal(t, int64(0), sliced.Capacity.Value())
		assert.Equal(t, int64(0), part.Capacity.Value())
		assert.Empty(t, part.RemainingProfiles)
		assert.Equal(t, workercore.AcceleratorSlicedDetail{}, poolAcceleratorSlicedDetail([]workercore.Devices{extPart}, testAcceleratorKey))
	})

	t.Run("Mixed pool combines EX across Managed and External while SH SL PT and SlicedDetail reflect Managed only", func(t *testing.T) {
		managedDev := externalNodeDevices("node-managed", nil, workercore.DeviceAllocatorModeManaged,
			unpartitionedCard(cardFree()),
			partCard,
		)
		extDev := externalNodeDevices("node-ext", nil, workercore.DeviceAllocatorModeExternal,
			unpartitionedCard(cardFree()),
			unpartitionedCard(cardFree()),
			unpartitionedCard(cardExclusive()),
		)
		devs := []workercore.Devices{managedDev, extDev}
		excl, shared, sliced, part := getAcceleratorResources(devs, testAcceleratorKey)

		// EX: 1 managed unpartitioned (1 free) + 3 external unpartitioned (2 free) = 4 cap, 3 rem, 2 orm.
		assert.Equal(t, int64(4), excl.Capacity.Value())
		assert.Equal(t, int64(3), excl.Remaining.Value())
		assert.Equal(t, int64(2), excl.OnceMaxRequest.Value())

		// SH: only managed unpartitioned card (1 * 10 = 10 cap, 10 rem, 1 orm).
		assert.Equal(t, int64(10), shared.Capacity.Value())
		assert.Equal(t, int64(10), shared.Remaining.Value())
		assert.Equal(t, int64(1), shared.OnceMaxRequest.Value())

		// SL: only managed logical card (1 * 100 = 100 cap, 100 rem, 100 orm).
		assert.Equal(t, int64(100), sliced.Capacity.Value())
		assert.Equal(t, int64(100), sliced.Remaining.Value())
		assert.Equal(t, int64(100), sliced.OnceMaxRequest.Value())

		// PT: only managed partitioned card (7 cap, 7 rem, 1 orm).
		assert.Equal(t, int64(7), part.Capacity.Value())
		assert.Equal(t, int64(7), part.Remaining.Value())
		assert.Equal(t, int64(1), part.OnceMaxRequest.Value())

		slicedDetail := poolAcceleratorSlicedDetail(devs, testAcceleratorKey)
		assert.Equal(t, int32(10), slicedDetail.Logical.Count)
		assert.Equal(t, int32(7), slicedDetail.Physical.Count)
	})
}

func TestInstanceTypeReconciler_ExternalAndMixedPoolStatus(t *testing.T) {
	key := testAcceleratorKey
	poolLabels := map[string]string{
		systemname.ManagedLabelKey:                        "true",
		nodefeature.AcceleratableFeatureLabelPrefix + key: "true",
		core.LabelOSStable:                                "linux",
		core.LabelArchStable:                              "amd64",
	}

	rf := &kueue.ResourceFlavor{
		ObjectMeta: meta.ObjectMeta{
			Name: "gpustack--generic--nvidia-a10g-linux-amd64-2d",
			Labels: map[string]string{
				nodefeature.NodeAcceleratableLabelKey:             "true",
				nodefeature.AcceleratableFeatureLabelPrefix + key: "true",
				core.LabelOSStable:                                "linux",
				core.LabelArchStable:                              "amd64",
			},
		},
	}
	systemmeta.NoteResource(rf, _ResourceFlavorResType, map[string]string{
		"manufacturer": nodefeature.ManufacturerNVIDIA,
		"product":      "NVIDIA A10G",
		"family":       "Ampere",
		"memory":       "24Gi",
		"cores":        "80",
	})

	t.Run("External pool publishes AllocatorMode=External and zeroes SH/SL/PT/SlicedDetail", func(t *testing.T) {
		it := &workercore.InstanceType{
			ObjectMeta: meta.ObjectMeta{Name: "it-ext"},
			Spec: workercore.InstanceTypeSpec{
				Acceleratable:    true,
				GeneralGroup:     "generic",
				AcceleratorGroup: key,
				OS:               "linux",
				Arch:             "amd64",
			},
		}
		extDev := externalNodeDevices("node-ext", poolLabels, workercore.DeviceAllocatorModeExternal,
			unpartitionedCard(cardFree()),
			unpartitionedCard(cardExclusive()),
		)
		cli := buildInstanceTypeClient(it, rf, &extDev)
		reconcileInstanceTypeN(t, cli, it.Name, 3)

		got := getInstanceType(t, cli, it.Name)
		assert.Equal(t, workercore.DeviceAllocatorModeExternal, got.Status.Detail.AllocatorMode)
		assert.Equal(t, workercore.AcceleratorSlicedDetail{}, got.Status.Detail.SlicedDetail)
		assert.Equal(t, int64(2), got.Status.Accelerator.Capacity.Value())
		assert.Equal(t, int64(1), got.Status.Accelerator.Remaining.Value())
		assert.Equal(t, int64(0), got.Status.AcceleratorShared.Capacity.Value())
		assert.Equal(t, int64(0), got.Status.AcceleratorSliced.Capacity.Value())
		assert.Equal(t, int64(0), got.Status.AcceleratorPartitioned.Capacity.Value())
	})

	t.Run("Pattern A coexistence pool publishes EX from External Exclusive and SH from External Shared", func(t *testing.T) {
		t.Cleanup(nodefeature.ApplyExternalSharedConfigForTest(map[string]nodefeature.ExternalSharedConfig{
			nodefeature.ManufacturerNVIDIA: {Enabled: true, ResourceName: "nvidia.com/gpu.shared"},
		}))
		it := &workercore.InstanceType{
			ObjectMeta: meta.ObjectMeta{Name: "it-ext-coexist"},
			Spec: workercore.InstanceTypeSpec{
				Acceleratable:    true,
				GeneralGroup:     "generic",
				AcceleratorGroup: key,
				OS:               "linux",
				Arch:             "amd64",
			},
		}
		exclCards := make([]nodeCard, 8)
		sharedCards := make([]nodeCard, 8)
		for i := range 8 {
			exclCards[i] = unpartitionedCard(cardFree())
			sharedCards[i] = unpartitionedCard(cardFree())
		}
		nodeA := externalNodeDevices("node-ext-excl", poolLabels, workercore.DeviceAllocatorModeExternal, exclCards...)
		nodeB := externalSharedNodeDevices("node-ext-shared", poolLabels, sharedCards...)
		cli := buildInstanceTypeClient(it, rf, &nodeA, &nodeB)
		reconcileInstanceTypeN(t, cli, it.Name, 3)

		got := getInstanceType(t, cli, it.Name)
		assert.Equal(t, workercore.DeviceAllocatorModeExternal, got.Status.Detail.AllocatorMode)
		assert.Equal(t, int64(8), got.Status.Accelerator.Capacity.Value())
		assert.Equal(t, int64(8), got.Status.Accelerator.Remaining.Value())
		assert.Equal(t, int64(8), got.Status.Accelerator.OnceMaxRequest.Value())
		assert.Equal(t, int64(80), got.Status.AcceleratorShared.Capacity.Value())
		assert.Equal(t, int64(80), got.Status.AcceleratorShared.Remaining.Value())
		assert.Equal(t, int64(80), got.Status.AcceleratorShared.OnceMaxRequest.Value())
		assert.Equal(t, int64(0), got.Status.AcceleratorSliced.Capacity.Value())
		assert.Equal(t, int64(0), got.Status.AcceleratorPartitioned.Capacity.Value())
	})

	t.Run("CPU-only InstanceType leaves AllocatorMode empty", func(t *testing.T) {
		settingtest.MergeDelegatedSettings(t, map[string]string{"instance-type-aware-cpu-manufacturer": "true"})
		t.Cleanup(func() {
			settingtest.MergeDelegatedSettings(t, map[string]string{"instance-type-aware-cpu-manufacturer": "false"})
		})
		cpuRF := &kueue.ResourceFlavor{
			ObjectMeta: meta.ObjectMeta{
				Name: "gpustack--amd-epyc-linux-amd64-16c",
				Labels: map[string]string{
					nodefeature.NodeAcceleratableLabelKey:              "false",
					nodefeature.GeneralFeatureLabelPrefix + "amd-epyc": "true",
					core.LabelOSStable:                                 "linux",
					core.LabelArchStable:                               "amd64",
				},
			},
		}
		systemmeta.NoteResource(cpuRF, _ResourceFlavorResType, map[string]string{
			"manufacturer": "amd",
			"product":      "EPYC",
		})
		it := &workercore.InstanceType{
			ObjectMeta: meta.ObjectMeta{Name: "it-cpu"},
			Spec: workercore.InstanceTypeSpec{
				Acceleratable: false,
				GeneralGroup:  "amd-epyc",
				OS:            "linux",
				Arch:          "amd64",
			},
		}
		cli := buildInstanceTypeClient(it, cpuRF)
		reconcileInstanceTypeN(t, cli, it.Name, 3)

		got := getInstanceType(t, cli, it.Name)
		assert.Equal(t, workercore.DeviceAllocatorMode(""), got.Status.Detail.AllocatorMode)
	})

	t.Run("Status-only Devices without matching Spec group keeps Detail unready", func(t *testing.T) {
		it := &workercore.InstanceType{
			ObjectMeta: meta.ObjectMeta{Name: "it-status-only"},
			Spec: workercore.InstanceTypeSpec{
				Acceleratable:    true,
				GeneralGroup:     "generic",
				AcceleratorGroup: key,
				OS:               "linux",
				Arch:             "amd64",
			},
		}
		statusOnlyDev := workercore.Devices{
			ObjectMeta: meta.ObjectMeta{
				Name:   "node-status-only",
				Labels: poolLabels,
			},
			Status: workercore.DevicesStatus{
				Groups: []workercore.DevicesAllocationGroup{{
					ID:           "a10g",
					Manufacturer: nodefeature.ManufacturerNVIDIA,
					Accelerators: []workercore.AcceleratorAllocation{cardFree()},
				}},
			},
		}
		cli := buildInstanceTypeClient(it, rf, &statusOnlyDev)
		reconcileInstanceTypeN(t, cli, it.Name, 2)
		got := getInstanceType(t, cli, it.Name)
		assert.False(t, got.Status.Detail.AcceleratorReady(),
			"Status.Groups without matching Spec.Groups must not mark Detail ready with empty AllocatorMode")
		assert.Equal(t, workercore.DeviceAllocatorMode(""), got.Status.Detail.AllocatorMode)
	})
}

// TestExternalTASConservation wires Detector source-side NodeFeature gating -> NodeFlavorReconciler
// -> NodeQueueReconciler (validateTASFlavors) -> InstanceTypeReconciler on a 2-node External pool.
// Phase 1: Node A advertises nvidia.com/gpu=4 and Node B advertises 0; Detector withholds Node B's
// acceleratable key labels while keeping acceleratable=true, and ClusterQueue stays TopologyReady=True
// with nominal quota 4*M (zero NonConservedQuota).
// Phase 2: Node B advertises Capacity=4, Allocatable=4; Detector publishes its labels and quota
// converges to 8*M with EX.Capacity=8.
// Phase 3: Node B undergoes a transient vendor plugin restart (Capacity=4, Allocatable=0); Detector
// retains Node B's labels so ClusterQueue quota stays steady at 8*M (zero HoldAndDrain churn),
// while BuildDesiredStatus drops Node B's live Remaining to 0 (EX.Remaining=4 across the pool).
func TestExternalTASConservation(t *testing.T) {
	ctx := context.Background()
	settingtest.MergeDelegatedSettings(t, map[string]string{
		"instance-type-aware-cpu-manufacturer": "false",
		"instance-type-derived-from-node":      "true",
	})

	nvRes := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeExclusive)
	profile := topologyProfile([]string{core.LabelHostname})
	topo := &kueue.Topology{
		ObjectMeta: meta.ObjectMeta{Name: topologyName(profile)},
		Spec: kueue.TopologySpec{
			Levels: []kueue.TopologyLevel{{NodeLabel: core.LabelHostname}},
		},
	}

	extGroup := device.DevicesGroupList{{
		ID:            "a10g",
		Manufacturer:  nodefeature.ManufacturerNVIDIA,
		Name:          "NVIDIA A10G",
		AllocatorMode: workercore.DeviceAllocatorModeExternal,
		Accelerators: []workercore.Accelerator{
			{ID: "GPU-0", Index: 0},
			{ID: "GPU-1", Index: 1},
			{ID: "GPU-2", Index: 2},
			{ID: "GPU-3", Index: 3},
		},
	}}

	buildExternalNodeAndDevices := func(name, capGPU, allocGPU string) (*core.Node, *workercore.Devices) {
		nd := newManagedCPUNode(name, 48, 192, 100)
		nd.Labels[core.LabelHostname] = name
		delete(nd.Labels, nodefeature.NodeCPUOnlyLabelKey)
		if capGPU != "" {
			nd.Status.Capacity[nvRes] = resource.MustParse(capGPU)
		}
		nd.Status.Allocatable = nd.Status.Capacity.DeepCopy()
		if allocGPU != "" {
			nd.Status.Allocatable[nvRes] = resource.MustParse(allocGPU)
		}
		// Wire Detector's source-side NodeFeature gating directly using NodeExternalAdvertisedCapacity.
		nfLabels := detector.ExternalNodeFeatureLabels(
			extGroup, extGroup, true, deviceplugin.NodeExternalAdvertisedCapacity(nd),
		)
		for k, v := range nfLabels {
			nd.Labels[k] = v
		}
		devsLabels := map[string]string{
			systemname.ManagedLabelKey: "true",
			core.LabelOSStable:         "linux",
			core.LabelArchStable:       "amd64",
		}
		if v, ok := nfLabels[nodefeature.AcceleratableFeatureLabelPrefix+testAcceleratorKey]; ok {
			devsLabels[nodefeature.AcceleratableFeatureLabelPrefix+testAcceleratorKey] = v
		}
		devs := &workercore.Devices{
			ObjectMeta: meta.ObjectMeta{
				Name:   name,
				Labels: devsLabels,
			},
			Spec: workercore.DevicesSpec{Groups: []workercore.DevicesGroup{*extGroup[0].DeepCopy()}},
		}
		status, _ := deviceplugin.BuildDesiredStatus(
			logr.Discard(), devs, &core.PodList{},
			deviceplugin.WithNodeCapacity(deviceplugin.NodeExternalCapacity(nd)),
		)
		devs.Status = status
		return nd, devs
	}

	nodeA, devA := buildExternalNodeAndDevices("node-a", "4", "4")
	nodeB, devB := buildExternalNodeAndDevices("node-b", "0", "0")
	// Verify Detector kept acceleratable=true on Node B while withholding nvidia-a10g labels.
	assert.Equal(t, "true", nodeB.Labels[nodefeature.NodeAcceleratableLabelKey])
	assert.NotContains(t, nodeB.Labels, nodefeature.AcceleratableFeatureLabelPrefix+testAcceleratorKey)
	assert.NotContains(t, devB.Labels, nodefeature.AcceleratableFeatureLabelPrefix+testAcceleratorKey)

	cli := ctrlfake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjectTracker(clitesting.NewObjectTracker(scheme.Scheme, scheme.Codecs.UniversalDecoder())).
		WithStatusSubresource(
			&workercore.InstanceType{},
			&workercore.AcceleratorType{},
			&kueue.ClusterQueue{},
		).
		WithIndex(&core.Node{}, IndexingNodeByScheduleFlavor, indexNodeByScheduleFlavor).
		WithObjects(topo, nodeA, nodeB, devA, devB).
		Build()

	flavorName := deviceFlavorName(nodeA)
	require.NotEmpty(t, flavorName)

	reconcileChain := func(itName string) (*kueue.ClusterQueue, *workercore.InstanceType) {
		reconcileNodeFlavor(t, cli, flavorName)
		reconcileInstanceTypeN(t, cli, itName, 2)
		nq := &NodeQueueReconciler{Client: cli}
		_, err := nq.Reconcile(ctx, ctrlreconcile.Request{NamespacedName: ctrlcli.ObjectKey{Name: itName}})
		require.NoError(t, err)
		reconcileInstanceTypeN(t, cli, itName, 2)

		cq := new(kueue.ClusterQueue)
		require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKey{Name: itName}, cq))
		it := getInstanceType(t, cli, itName)
		return cq, it
	}

	// Phase 1: only Node A advertises external GPUs.
	reconcileNodeFlavor(t, cli, flavorName)
	itList := new(workercore.InstanceTypeList)
	require.NoError(t, cli.List(ctx, itList))
	require.Len(t, itList.Items, 1)
	itName := itList.Items[0].Name

	cq, it := reconcileChain(itName)
	assert.True(t, nodeQueueConditionTopologyReady.IsTrue(cq), "ClusterQueue must stay TopologyReady=True")
	assert.NotEqual(t, "NonConservedQuota", nodeQueueConditionTopologyReady.GetReason(cq))
	require.Len(t, cq.Spec.ResourceGroups, 1)
	require.Len(t, cq.Spec.ResourceGroups[0].Flavors, 1)
	assert.Equal(t, int64(4)*nodefeature.CreditsPerAccelerator,
		cq.Spec.ResourceGroups[0].Flavors[0].Resources[0].NominalQuota.Value())
	assert.Equal(t, workercore.DeviceAllocatorModeExternal, it.Status.Detail.AllocatorMode)
	assert.Equal(t, int64(4), it.Status.Accelerator.Capacity.Value())
	assert.Equal(t, int64(4), it.Status.Accelerator.Remaining.Value())
	assert.Equal(t, int64(0), it.Status.AcceleratorShared.Capacity.Value())
	assert.Equal(t, int64(0), it.Status.AcceleratorSliced.Capacity.Value())

	// Phase 2: external vendor plugin starts on Node B; Detector publishes labels and ledger becomes active.
	updatedNodeB, updatedDevB := buildExternalNodeAndDevices("node-b", "4", "4")
	updatedNodeB.ResourceVersion = nodeB.ResourceVersion
	require.NoError(t, cli.Update(ctx, updatedNodeB))
	updatedDevB.ResourceVersion = devB.ResourceVersion
	require.NoError(t, cli.Update(ctx, updatedDevB))

	cq, it = reconcileChain(itName)
	assert.True(t, nodeQueueConditionTopologyReady.IsTrue(cq), "ClusterQueue must remain TopologyReady=True after Node B joins")
	require.Len(t, cq.Spec.ResourceGroups, 1)
	require.Len(t, cq.Spec.ResourceGroups[0].Flavors, 1)
	assert.Equal(t, int64(8)*nodefeature.CreditsPerAccelerator,
		cq.Spec.ResourceGroups[0].Flavors[0].Resources[0].NominalQuota.Value())
	assert.Equal(t, workercore.DeviceAllocatorModeExternal, it.Status.Detail.AllocatorMode)
	assert.Equal(t, int64(8), it.Status.Accelerator.Capacity.Value())
	assert.Equal(t, int64(8), it.Status.Accelerator.Remaining.Value())
	assert.Equal(t, int64(0), it.Status.AcceleratorShared.Capacity.Value())
	assert.Equal(t, int64(0), it.Status.AcceleratorSliced.Capacity.Value())

	// Phase 3: transient vendor plugin restart on Node B (Capacity=4, Allocatable=0).
	// Detector retains Node B's labels so ClusterQueue quota does not flap, while Node B's
	// live ledger drops Remaining to 0 immediately.
	restartingNodeB, restartingDevB := buildExternalNodeAndDevices("node-b", "4", "0")
	restartingNodeB.ResourceVersion = updatedNodeB.ResourceVersion
	require.NoError(t, cli.Update(ctx, restartingNodeB))
	restartingDevB.ResourceVersion = updatedDevB.ResourceVersion
	require.NoError(t, cli.Update(ctx, restartingDevB))

	cq, it = reconcileChain(itName)
	assert.True(t, nodeQueueConditionTopologyReady.IsTrue(cq), "ClusterQueue must stay TopologyReady=True during plugin restart")
	assert.Equal(t, int64(8)*nodefeature.CreditsPerAccelerator,
		cq.Spec.ResourceGroups[0].Flavors[0].Resources[0].NominalQuota.Value(),
		"transient Allocatable=0 while Capacity=4 must not shrink ClusterQueue quota")
	assert.Equal(t, int64(4), it.Status.Accelerator.Remaining.Value(),
		"live Remaining must immediately exclude restarting Node B")
}

func externalSharedNodeDevices(
	name string,
	labels map[string]string,
	cards ...nodeCard,
) workercore.Devices {
	dev := externalNodeDevices(name, labels, workercore.DeviceAllocatorModeExternal, cards...)
	for i := range dev.Spec.Groups {
		dev.Spec.Groups[i].ExternalResourceMode = workercore.ExternalResourceModeShared
	}
	return dev
}

func TestGetAcceleratorResources_ExternalSharedAndCoexistence(t *testing.T) {
	t.Cleanup(nodefeature.ApplyExternalSharedConfigForTest(map[string]nodefeature.ExternalSharedConfig{
		nodefeature.ManufacturerNVIDIA: {Enabled: true, ResourceName: "nvidia.com/gpu.shared"},
	}))

	const shareUnit = int32(nodefeature.ResourceMaxUnits / nodefeature.SharedResourceMaxSize)
	cardDegradedPartial := workercore.AcceleratorAllocation{
		Mode:      workercore.DeviceAllocationModeNone,
		Remaining: 5 * shareUnit,
	}
	cardUnavailable := workercore.AcceleratorAllocation{
		Mode:      workercore.DeviceAllocationModeNone,
		Remaining: 0,
	}
	cardSharedUsed := func(usedShares int32) workercore.AcceleratorAllocation {
		return workercore.AcceleratorAllocation{
			Mode:      workercore.DeviceAllocationModeShared,
			Allocated: usedShares * shareUnit,
			Remaining: (nodefeature.SharedResourceMaxSize - usedShares) * shareUnit,
		}
	}

	t.Run("8-card External Shared Pattern B node reports EX=0 SH=80 and SH OnceMaxRequest=80", func(t *testing.T) {
		cards := make([]nodeCard, 8)
		for i := range cards {
			cards[i] = unpartitionedCard(cardFree())
		}
		dev := externalSharedNodeDevices("node-ext-shared-8", nil, cards...)
		excl, shared, sliced, part := getAcceleratorResources([]workercore.Devices{dev}, testAcceleratorKey)

		assert.Equal(t, int64(0), excl.Capacity.Value())
		assert.Equal(t, int64(0), excl.Remaining.Value())
		assert.Equal(t, int64(0), excl.OnceMaxRequest.Value())

		assert.Equal(t, int64(80), shared.Capacity.Value())
		assert.Equal(t, int64(80), shared.Remaining.Value())
		assert.Equal(t, int64(80), shared.OnceMaxRequest.Value())

		assert.Equal(t, int64(0), sliced.Capacity.Value())
		assert.Equal(t, int64(0), sliced.Remaining.Value())
		assert.Equal(t, int64(0), sliced.OnceMaxRequest.Value())

		assert.Equal(t, int64(0), part.Capacity.Value())
		assert.Equal(t, int64(0), part.Remaining.Value())
		assert.Equal(t, int64(0), part.OnceMaxRequest.Value())
	})

	t.Run("1-card External Shared node reports SH OnceMaxRequest=10", func(t *testing.T) {
		dev := externalSharedNodeDevices("node-ext-shared-1", nil, unpartitionedCard(cardFree()))
		excl, shared, _, _ := getAcceleratorResources([]workercore.Devices{dev}, testAcceleratorKey)

		assert.Equal(t, int64(0), excl.Capacity.Value())
		assert.Equal(t, int64(10), shared.Capacity.Value())
		assert.Equal(t, int64(10), shared.Remaining.Value())
		assert.Equal(t, int64(10), shared.OnceMaxRequest.Value())
	})

	t.Run("External Shared degraded Mode=None partial card, Mode=Shared card, and unhealthy card", func(t *testing.T) {
		unhealthy := unpartitionedCard(cardFree())
		unhealthy.capability.Unhealthy = true
		dev := externalSharedNodeDevices("node-ext-shared-partial", nil,
			unpartitionedCard(cardDegradedPartial), // 5 free shares (Mode=None, partial)
			unpartitionedCard(cardSharedUsed(3)),   // 7 free shares (Mode=Shared)
			unpartitionedCard(cardUnavailable),     // 0 free shares
			unhealthy,                              // 0 free shares, still in Capacity
		)
		excl, shared, sliced, part := getAcceleratorResources([]workercore.Devices{dev}, testAcceleratorKey)

		assert.Equal(t, int64(0), excl.Capacity.Value())
		assert.Equal(t, int64(0), excl.Remaining.Value())
		assert.Equal(t, int64(0), excl.OnceMaxRequest.Value())

		assert.Equal(t, int64(40), shared.Capacity.Value())
		assert.Equal(t, int64(12), shared.Remaining.Value())
		assert.Equal(t, int64(12), shared.OnceMaxRequest.Value())

		assert.Equal(t, int64(0), sliced.Capacity.Value())
		assert.Equal(t, int64(0), part.Capacity.Value())
	})

	t.Run("Pattern A coexistence: Node A External Exclusive 8 cards + Node B External Shared 80 shares", func(t *testing.T) {
		exclCards := make([]nodeCard, 8)
		sharedCards := make([]nodeCard, 8)
		for i := range 8 {
			exclCards[i] = unpartitionedCard(cardFree())
			sharedCards[i] = unpartitionedCard(cardFree())
		}
		nodeA := externalNodeDevices("node-ext-excl", nil, workercore.DeviceAllocatorModeExternal, exclCards...)
		nodeA.Spec.Groups[0].ExternalResourceMode = workercore.ExternalResourceModeExclusive
		nodeB := externalSharedNodeDevices("node-ext-shared", nil, sharedCards...)

		devs := []workercore.Devices{nodeA, nodeB}
		excl, shared, sliced, part := getAcceleratorResources(devs, testAcceleratorKey)

		assert.Equal(t, int64(8), excl.Capacity.Value())
		assert.Equal(t, int64(8), excl.Remaining.Value())
		assert.Equal(t, int64(8), excl.OnceMaxRequest.Value())

		assert.Equal(t, int64(80), shared.Capacity.Value())
		assert.Equal(t, int64(80), shared.Remaining.Value())
		assert.Equal(t, int64(80), shared.OnceMaxRequest.Value())

		assert.Equal(t, int64(0), sliced.Capacity.Value())
		assert.Equal(t, int64(0), part.Capacity.Value())
		assert.Equal(t, workercore.DeviceAllocatorModeExternal, poolAcceleratorAllocatorMode(devs, testAcceleratorKey))
	})

	t.Run("Mixed Managed + External Shared pool preserves Managed per-card ormShared and External Shared total-shares ormShared", func(t *testing.T) {
		managedNode := externalNodeDevices("node-managed", nil, workercore.DeviceAllocatorModeManaged,
			unpartitionedCard(cardFree()),
			unpartitionedCard(cardFree()),
		)
		extSharedNode := externalSharedNodeDevices("node-ext-shared", nil,
			unpartitionedCard(cardSharedUsed(2)), // 8 free shares
		)
		devs := []workercore.Devices{managedNode, extSharedNode}
		excl, shared, sliced, _ := getAcceleratorResources(devs, testAcceleratorKey)

		// EX: 2 managed cards only.
		assert.Equal(t, int64(2), excl.Capacity.Value())
		assert.Equal(t, int64(2), excl.Remaining.Value())
		assert.Equal(t, int64(2), excl.OnceMaxRequest.Value())

		// SH: 20 (managed) + 10 (ext shared) = 30 cap; 20 + 8 = 28 rem; orm = max(2, 8) = 8.
		assert.Equal(t, int64(30), shared.Capacity.Value())
		assert.Equal(t, int64(28), shared.Remaining.Value())
		assert.Equal(t, int64(8), shared.OnceMaxRequest.Value())

		// SL: 200 (managed only).
		assert.Equal(t, int64(200), sliced.Capacity.Value())
		assert.Equal(t, workercore.DeviceAllocatorModeMixed, poolAcceleratorAllocatorMode(devs, testAcceleratorKey))
	})

	t.Run("Pattern B rollout treats unstamped External group as External Shared", func(t *testing.T) {
		t.Cleanup(nodefeature.ApplyExternalSharedConfigForTest(map[string]nodefeature.ExternalSharedConfig{
			nodefeature.ManufacturerNVIDIA: {Enabled: true},
		}))
		cards := make([]nodeCard, 8)
		for i := range cards {
			cards[i] = unpartitionedCard(cardFree())
		}
		dev := externalNodeDevices("node-ext-patb-rollout", nil, workercore.DeviceAllocatorModeExternal, cards...)
		excl, shared, sliced, part := getAcceleratorResources([]workercore.Devices{dev}, testAcceleratorKey)

		assert.Equal(t, int64(0), excl.Capacity.Value())
		assert.Equal(t, int64(0), excl.Remaining.Value())
		assert.Equal(t, int64(80), shared.Capacity.Value())
		assert.Equal(t, int64(80), shared.Remaining.Value())
		assert.Equal(t, int64(80), shared.OnceMaxRequest.Value())
		assert.Equal(t, int64(0), sliced.Capacity.Value())
		assert.Equal(t, int64(0), part.Capacity.Value())
	})
}
