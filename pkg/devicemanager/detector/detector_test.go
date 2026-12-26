package detector

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	yaml "gopkg.in/yaml.v3"
	core "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8sruntime "k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	clienttesting "k8s.io/client-go/testing"
	"k8s.io/utils/ptr"
	nfd "sigs.k8s.io/node-feature-discovery/api/nfd/v1alpha1"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/device"
	allocatormock "gpustack.ai/gpustack/pkg/devicemanager/allocator/mock"
	"gpustack.ai/gpustack/pkg/devicemanager/kuberess"
	"gpustack.ai/gpustack/pkg/devicemanager/mockspec"
	"gpustack.ai/gpustack/pkg/deviceplugin"
	"gpustack.ai/gpustack/pkg/kubeclients/kubernetes"
	kubefake "gpustack.ai/gpustack/pkg/kubeclients/kubernetes/fake"
	"gpustack.ai/gpustack/pkg/kubemeta"
	"gpustack.ai/gpustack/pkg/nodefeature"
	"gpustack.ai/gpustack/pkg/system"
	"gpustack.ai/gpustack/pkg/systemname"
	"gpustack.ai/gpustack/pkg/utils/varx"
)

// TestAcceleratableDevicesSelectorLabels pins that the Devices selector labels are derived from the
// feature labels being published this pass, NOT read back off the node. The node here carries only
// the stable os/arch (NFD has not merged the accelerator feature labels yet), yet the feature key
// must still appear in the result — this guards the real-cluster regression where a freshly
// onboarded node's Devices stayed unstamped, so the three-view and AdmissionCheck could not find it.
// It also pins what the detector STRIPS from the flavor's NodeLabels: gpustack.ai/managed and the
// general(CPU) key (both worker-owned — see worker.TestNodeDevicesControlLabels for the mirror) plus
// the .count sizing pin, leaving only the accelerator selector keys + os/arch.
func TestAcceleratableDevicesSelectorLabels(t *testing.T) {
	const featKey = nodefeature.AcceleratableFeatureLabelPrefix + "nvidia-tesla-t4"

	// A node NFD has not yet labeled with the accelerator feature (only the stable os/arch). It is
	// managed, but that mark lives on the flavor's NodeLabels (ExtractNodeFlavors stamps
	// gpustack.ai/managed=true) and must be stripped here — the worker's NodeDevicesReconciler owns it.
	node := &core.Node{ObjectMeta: meta.ObjectMeta{Labels: map[string]string{
		core.LabelOSStable:         "linux",
		core.LabelArchStable:       "amd64",
		systemname.ManagedLabelKey: "true",
	}}}

	cases := []struct {
		name      string
		published map[string]string
		want      map[string]string
	}{
		{
			name: "feature published this pass yields the selector labels",
			published: map[string]string{
				featKey:              "true",
				featKey + ".count":   "4",
				featKey + ".product": "Tesla-T4",
				featKey + ".memory":  "16Gi",
			},
			want: map[string]string{
				core.LabelOSStable:   "linux",
				core.LabelArchStable: "amd64",
				featKey:              "true",
			},
		},
		{
			// Even when the pass resolves a REAL CPU key (vendor + family/id present), the paired
			// general(CPU) key must be filtered out — the worker owns the CPU key on the Devices.
			name: "a resolved real CPU key is still filtered out",
			published: map[string]string{
				featKey:            "true",
				featKey + ".count": "2",
				"feature.node.kubernetes.io/cpu-model.vendor_id": "AuthenticAMD",
				"feature.node.kubernetes.io/cpu-model.family":    "25",
				"feature.node.kubernetes.io/cpu-model.id":        "1",
			},
			want: map[string]string{
				core.LabelOSStable:   "linux",
				core.LabelArchStable: "amd64",
				featKey:              "true",
			},
		},
		{
			name:      "nothing published yet yields no selector labels",
			published: map[string]string{},
			want:      nil,
		},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			got := acceleratableDevicesSelectorLabels(node, c.published)
			assert.Equal(t, c.want, got)
			assert.NotContains(t, got, systemname.ManagedLabelKey,
				"gpustack.ai/managed (stamped on the flavor's NodeLabels) is stripped — the worker owns it")
			for k := range got {
				assert.False(t, strings.HasPrefix(k, nodefeature.GeneralFeatureLabelPrefix),
					"no general(CPU) key survives — the worker owns it on the Devices")
			}
		})
	}
}

// TestAlignDeviceGroups pins that an existing group's re-detected content, including its
// accelerators' slicing capability, is persisted in the aligned output rather than discarded. This
// guards the regression where the alignment indexed the freshly detected group into the existing
// group's slot, correctly marked it changed, but then rebuilt the returned list from the original
// (stale) slice — so only added/removed groups ever took effect, and a capability change on an
// existing group required deleting the node's Devices object to pick up.
func TestAlignDeviceGroups(t *testing.T) {
	const (
		manufacturer = "nvidia"
		groupID      = "group-0"
	)
	allowed := sets.New(manufacturer)

	baseGroup := func(status device.AcceleratorStatus) device.DevicesGroup {
		return device.DevicesGroup{
			ID:           groupID,
			Manufacturer: manufacturer,
			Name:         "Tesla-T4",
			Accelerators: []device.Accelerator{
				{ID: "gpu-0", Status: status},
			},
		}
	}

	cases := []struct {
		name    string
		aGroups device.DevicesGroupList
		eGroups device.DevicesGroupList
		want    device.DevicesGroupList
	}{
		{
			name: "existing group's physical slicing profile change is persisted",
			aGroups: device.DevicesGroupList{
				baseGroup(device.AcceleratorStatus{}),
			},
			eGroups: device.DevicesGroupList{
				baseGroup(device.AcceleratorStatus{
					PhysicalSliced: device.AcceleratorPhysicalSliced{
						Profiles: []device.AcceleratorPhysicalSlicedProfile{
							{Name: "1g.5gb", Count: 7},
						},
						Count: 7,
					},
				}),
			},
			want: device.DevicesGroupList{
				baseGroup(device.AcceleratorStatus{
					PhysicalSliced: device.AcceleratorPhysicalSliced{
						Profiles: []device.AcceleratorPhysicalSlicedProfile{
							{Name: "1g.5gb", Count: 7},
						},
						Count: 7,
					},
				}),
			},
		},
		{
			name: "existing group's logical slicing count change is persisted",
			aGroups: device.DevicesGroupList{
				baseGroup(device.AcceleratorStatus{
					LogicalSliced: device.AcceleratorLogicalSliced{Count: 4},
				}),
			},
			eGroups: device.DevicesGroupList{
				baseGroup(device.AcceleratorStatus{
					LogicalSliced: device.AcceleratorLogicalSliced{Count: 8},
				}),
			},
			want: device.DevicesGroupList{
				baseGroup(device.AcceleratorStatus{
					LogicalSliced: device.AcceleratorLogicalSliced{Count: 8},
				}),
			},
		},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			got, changed := alignDeviceGroups(c.aGroups, c.eGroups, allowed)
			assert.True(t, changed, "a capability change on an existing group must be reported as changed")
			assert.Equal(t, c.want, got)
		})
	}
}

// TestAlignDeviceGroups_RetainsUnhealthyAcceleratorsAcrossAllManufacturers pins that an
// accelerator the vendor reported as unhealthy is still an accelerator: the alignment keeps every
// card of the group and carries the health flag onto the card it belongs to.
//
// A card dropped from the group would take its health report with it, and a flag landing on the
// wrong card would condemn a healthy one. The case is the node the report describes: eight cards,
// one of them faulty.
func TestAlignDeviceGroups_RetainsUnhealthyAcceleratorsAcrossAllManufacturers(t *testing.T) {
	const (
		groupID     = "group-0"
		cardCount   = 8
		faultyIndex = 3
	)

	// group builds the node's group of cards, with the card at faultyIndex faulty when faulty is
	// true. The cards are enumerated in order, which is the order the alignment must keep them in.
	group := func(manufacturer string, faulty bool) device.DevicesGroup {
		accels := make([]device.Accelerator, 0, cardCount)
		for i := 0; i < cardCount; i++ {
			accels = append(accels, device.Accelerator{
				ID:    fmt.Sprintf("%s-%d", manufacturer, i),
				Index: uint32(i),
				Status: device.AcceleratorStatus{
					Unhealthy: faulty && i == faultyIndex,
				},
			})
		}
		return device.DevicesGroup{
			ID:           groupID,
			Manufacturer: manufacturer,
			Name:         "Test Accelerator",
			Accelerators: accels,
		}
	}

	for _, manufacturer := range nodefeature.GetKnownAcceleratableManufacturers() {
		t.Run(manufacturer, func(t *testing.T) {
			cases := []struct {
				name        string
				stored      device.DevicesGroup
				wantChanged bool
			}{
				{
					// The card failed since the ledger was written, so the pass has a health
					// change to publish as well as cards to keep.
					name:        "a card that became faulty is marked in place and retained",
					stored:      group(manufacturer, false),
					wantChanged: true,
				},
				{
					// The card was already faulty in the ledger, so nothing changed and the
					// alignment must say so rather than rewrite the group.
					name:        "a card that stays faulty is still retained",
					stored:      group(manufacturer, true),
					wantChanged: false,
				},
			}

			for _, c := range cases {
				t.Run(c.name, func(t *testing.T) {
					got, changed := alignDeviceGroups(
						device.DevicesGroupList{c.stored},
						device.DevicesGroupList{group(manufacturer, true)},
						sets.New(manufacturer),
					)
					assert.Equal(t, c.wantChanged, changed)

					require.Len(t, got, 1, "the group is kept")
					require.Len(t, got[0].Accelerators, cardCount,
						"an unhealthy accelerator is still an accelerator, so the group keeps every card")
					for i, accel := range got[0].Accelerators {
						assert.Equal(t, uint32(i), accel.Index, "the cards keep their enumeration order")
						assert.Equal(t, i == faultyIndex, accel.Status.Unhealthy,
							"the health report follows the card it belongs to")
					}
				})
			}
		})
	}
}

// TestAlignDeviceGroupsOrder pins the order the aligned list comes back in. The alignment appends
// newly detected groups ahead of the ones the ledger already carried and then preserves whatever
// order it stored, so the stored order used to record which detection pass first saw each group —
// a node that grew a second accelerator model ended up with that model's group first, and no later
// pass ever moved it. The list is now ordered by the hardware: accelerators by their enumeration
// index, groups by manufacturer and then by the first accelerator each holds.
// TestNodeWideDeviceGroups pins which accelerators the node-scoped RDMA distance is reduced over.
//
// One device-manager DaemonSet runs per manufacturer while a node has ONE NodeFeature, so on a
// mixed-vendor node several writers set `rdma.distance` on the same object. Reducing over this
// pass's groups alone made the key last-writer-wins between two values that are each correct for
// their own writer, and — because the stale-key removal deletes an RDMA key a pass did not report —
// made the two writers overwrite each other on every pass. The label's own definition is the closest
// distance ANY accelerator on the node has, so the reduction has to see the whole node.
func TestNodeWideDeviceGroups(t *testing.T) {
	group := func(manufacturer, id string) device.DevicesGroup {
		return device.DevicesGroup{
			ID:           id,
			Manufacturer: manufacturer,
			Accelerators: []device.Accelerator{{ID: id + "-0"}},
		}
	}
	ids := func(groups device.DevicesGroupList) []string {
		out := make([]string, 0, len(groups))
		for i := range groups {
			out = append(out, groups[i].Manufacturer+"/"+groups[i].ID)
		}
		return out
	}

	testCases := []struct {
		name    string
		own     device.DevicesGroupList
		stored  device.DevicesGroupList
		mine    sets.Set[string]
		want    []string
		wantOwn []string
	}{
		{
			name:    "another manufacturer's stored groups join the reduction",
			own:     device.DevicesGroupList{group("nvidia", "g0")},
			stored:  device.DevicesGroupList{group("nvidia", "g0"), group("amd", "g1")},
			mine:    sets.New("nvidia"),
			want:    []string{"nvidia/g0", "amd/g1"},
			wantOwn: []string{"nvidia/g0"},
		},
		{
			// THE criterion for the ownership filter. A stored group for a manufacturer this pass
			// owns is stale by definition — the pass just measured that hardware — so taking it back
			// would resurrect an accelerator that was removed.
			name:    "a stored group for a manufacturer this pass owns is not taken back",
			own:     device.DevicesGroupList{},
			stored:  device.DevicesGroupList{group("nvidia", "gone")},
			mine:    sets.New("nvidia"),
			want:    []string{},
			wantOwn: []string{},
		},
		{
			name:    "nothing to add returns this pass's own groups",
			own:     device.DevicesGroupList{group("amd", "g0")},
			stored:  device.DevicesGroupList{group("amd", "g0")},
			mine:    sets.New("amd"),
			want:    []string{"amd/g0"},
			wantOwn: []string{"amd/g0"},
		},
		{
			// The first pass on a node: nothing is stored yet, so the reduction is this pass's own
			// and converges once the other DaemonSet has written.
			name:    "an empty stored record adds nothing",
			own:     device.DevicesGroupList{group("nvidia", "g0")},
			stored:  nil,
			mine:    sets.New("nvidia"),
			want:    []string{"nvidia/g0"},
			wantOwn: []string{"nvidia/g0"},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// own is capped to its length so a same-backing-array append would be visible below
			// rather than silently fitting in spare capacity.
			own := tc.own[:len(tc.own):len(tc.own)]
			got := nodeWideDeviceGroups(own, tc.stored, tc.mine)
			assert.Equal(t, tc.want, ids(got), "the groups the distance is reduced over")
			// The detected inventory is published from the same slice, so the merge must not have
			// reached into it.
			assert.Equal(t, tc.wantOwn, ids(own), "the caller's own groups must be untouched")
		})
	}
}

// TestNodeWideFabricDomain pins why the fabric labels are reduced over the node-wide groups as well.
//
// The domain key claims something about every accelerator the node has. Reduced over one pass's own
// groups it makes that claim on the strength of one manufacturer's hardware, so a node holding both a
// super pod member and a GPU publishes the super pod's domain while the GPU is in no such domain at
// all. Two things go wrong at once: the key promises co-location the node does not offer, and — since
// the stale-key removal deletes a fabric key a pass did not report — the other manufacturer's pass
// then deletes it, every pass, forever. Reducing over the whole node fixes both, because every writer
// touching the object computes the same answer.
func TestNodeWideFabricDomain(t *testing.T) {
	inPod := device.DevicesGroup{
		ID: "npu", Manufacturer: "ascend",
		Accelerators: []device.Accelerator{{
			ID:       "npu-0",
			Topology: device.Topology{Fabric: &device.Fabric{Kind: "ub", ID: "7", MemberCount: 384}},
		}},
	}
	// A GPU carries no fabric record at all, which is disagreement rather than absence of evidence.
	gpu := device.DevicesGroup{
		ID: "gpu", Manufacturer: "nvidia",
		Accelerators: []device.Accelerator{{ID: "gpu-0"}},
	}
	own := device.DevicesGroupList{inPod}

	// Over this pass's own groups the domain looks unanimous, because the only accelerator the pass
	// can see is in it. This is the reading that was wrong.
	assert.Equal(t,
		map[string]string{
			nodefeature.NodeFabricDomainLabelKey:  "ub-7",
			nodefeature.NodeFabricMembersLabelKey: "384",
		},
		nodefeature.ConstructFabricNodeLabels(own),
		"one pass alone sees unanimity")

	// Over the whole node it is not unanimous, so no key is published at all.
	assert.Empty(t,
		nodefeature.ConstructFabricNodeLabels(
			nodeWideDeviceGroups(own, device.DevicesGroupList{inPod, gpu}, sets.New("ascend")),
		),
		"the node as a whole has no single domain")

	// And the other manufacturer's pass, whose own groups hold no fabric either way, computes that
	// same empty answer rather than a competing one.
	assert.Empty(t,
		nodefeature.ConstructFabricNodeLabels(
			nodeWideDeviceGroups(device.DevicesGroupList{gpu},
				device.DevicesGroupList{inPod, gpu}, sets.New("nvidia")),
		),
		"both writers agree, so neither deletes the other's key")
}

func TestAlignDeviceGroupsOrder(t *testing.T) {
	group := func(manufacturer, id string, indexes ...uint32) device.DevicesGroup {
		accels := make([]device.Accelerator, 0, len(indexes))
		for _, idx := range indexes {
			accels = append(accels, device.Accelerator{ID: fmt.Sprintf("%s-%d", id, idx), Index: idx})
		}
		return device.DevicesGroup{ID: id, Manufacturer: manufacturer, Accelerators: accels}
	}
	// ids flattens the aligned list into the walk order a consumer sees, so a case states one
	// expectation instead of a whole object tree. A group holding no accelerator contributes its
	// own id in parentheses: it would otherwise be invisible here, and an expectation could not
	// pin where such a group sorted.
	ids := func(groups device.DevicesGroupList) []string {
		out := make([]string, 0, len(groups))
		for i := range groups {
			if len(groups[i].Accelerators) == 0 {
				out = append(out, "("+groups[i].ID+")")
				continue
			}
			for j := range groups[i].Accelerators {
				out = append(out, groups[i].Accelerators[j].ID)
			}
		}
		return out
	}

	cases := []struct {
		name        string
		allowed     sets.Set[string]
		aGroups     device.DevicesGroupList
		eGroups     device.DevicesGroupList
		want        []string
		wantChanged bool
	}{
		{
			name:    "a newly detected group is not stored ahead of the ones already recorded",
			allowed: sets.New("nvidia"),
			aGroups: device.DevicesGroupList{group("nvidia", "l40s", 0, 1)},
			eGroups: device.DevicesGroupList{group("nvidia", "l40s", 0, 1), group("nvidia", "a10", 2)},
			want:    []string{"l40s-0", "l40s-1", "a10-2"},
			// The added group is a content change on its own.
			wantChanged: true,
		},
		{
			name:    "a stored order that is not canonical is rewritten",
			allowed: sets.New("nvidia"),
			aGroups: device.DevicesGroupList{group("nvidia", "a10", 2), group("nvidia", "l40s", 0, 1)},
			eGroups: device.DevicesGroupList{group("nvidia", "l40s", 0, 1), group("nvidia", "a10", 2)},
			want:    []string{"l40s-0", "l40s-1", "a10-2"},
			// Nothing about the hardware changed; the order alone is what has to be reported, or
			// the skewed ledger would never be rewritten.
			wantChanged: true,
		},
		{
			name:        "accelerators are ordered within their group",
			allowed:     sets.New("nvidia"),
			aGroups:     device.DevicesGroupList{group("nvidia", "l40s", 2, 0, 1)},
			eGroups:     device.DevicesGroupList{group("nvidia", "l40s", 2, 0, 1)},
			want:        []string{"l40s-0", "l40s-1", "l40s-2"},
			wantChanged: true,
		},
		{
			name:        "an already canonical list is reported unchanged",
			allowed:     sets.New("nvidia"),
			aGroups:     device.DevicesGroupList{group("nvidia", "l40s", 0, 1), group("nvidia", "a10", 2)},
			eGroups:     device.DevicesGroupList{group("nvidia", "l40s", 0, 1), group("nvidia", "a10", 2)},
			want:        []string{"l40s-0", "l40s-1", "a10-2"},
			wantChanged: false,
		},
		{
			name: "the manufacturer leads, not the index",
			// Only nvidia is detected this pass; the ascend group carries no fresh data and is
			// kept, which is what puts groups of two manufacturers through the same sort. Each
			// manufacturer numbers its own accelerators from 0, so ordering on the index alone
			// would interleave them — here the ascend group leads despite the higher index.
			allowed: sets.New("nvidia"),
			aGroups: device.DevicesGroupList{group("nvidia", "l40s", 0), group("ascend", "910b", 1)},
			eGroups: device.DevicesGroupList{group("nvidia", "l40s", 0)},
			want:    []string{"910b-1", "l40s-0"},
			// The stored order put nvidia first, so this pass rewrites it.
			wantChanged: true,
		},
		{
			name:        "a group holding no accelerator sorts last",
			allowed:     sets.New("nvidia"),
			aGroups:     device.DevicesGroupList{group("nvidia", "empty"), group("nvidia", "l40s", 0)},
			eGroups:     device.DevicesGroupList{group("nvidia", "empty"), group("nvidia", "l40s", 0)},
			want:        []string{"l40s-0", "(empty)"},
			wantChanged: true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, changed := alignDeviceGroups(c.aGroups, c.eGroups, c.allowed)
			assert.Equal(t, c.want, ids(got))
			assert.Equal(t, c.wantChanged, changed)

			// Whatever the input order, the result is a fixed point: re-aligning it reports no
			// further change, so a canonical ledger never rewrites itself.
			stable, stableChanged := alignDeviceGroups(got, c.eGroups, c.allowed)
			assert.Equal(t, ids(got), ids(stable))
			assert.False(t, stableChanged, "a second align must report nothing to change")
		})
	}
}

// TestControlOnNodeWithoutBlock pins the upgrade-across-ownership-change path: a Devices object
// created by v0.5.4 or earlier carries a NodeFeature controller reference, and the post-upgrade
// align pass must REPLACE it with the Node reference rather than append a second controller —
// the API server rejects two controller references, which is what froze every carried-over
// Devices at its pre-upgrade content (gpustack-operator#77).
func TestControlOnNodeWithoutBlock(t *testing.T) {
	nd := &core.Node{ObjectMeta: meta.ObjectMeta{Name: "node-0", UID: "uid-node"}}

	t.Run("a NodeFeature controller reference from a pre-upgrade release is replaced", func(t *testing.T) {
		devs := &workercore.Devices{ObjectMeta: meta.ObjectMeta{
			Name: "node-0",
			OwnerReferences: []meta.OwnerReference{
				{
					APIVersion:         "nfd.k8s-sigs.io/v1alpha1",
					Kind:               "NodeFeature",
					Name:               "node-0",
					UID:                "uid-nodefeature",
					Controller:         ptr.To(true),
					BlockOwnerDeletion: ptr.To(false),
				},
			},
		}}

		controlOnNodeWithoutBlock(devs, nd)

		refs := devs.GetOwnerReferences()
		assert.Len(t, refs, 1, "exactly one controller reference survives")
		assert.Equal(t, "Node", refs[0].Kind)
		assert.Equal(t, nd.UID, refs[0].UID)
		assert.True(t, ptr.Deref(refs[0].Controller, false))
		assert.False(t, ptr.Deref(refs[0].BlockOwnerDeletion, true))
	})

	t.Run("an existing Node controller reference is refreshed in place", func(t *testing.T) {
		devs := &workercore.Devices{}
		kubemeta.ControlOnWithoutBlock(devs, nd, core.SchemeGroupVersion.WithKind("Node"))

		controlOnNodeWithoutBlock(devs, nd)

		refs := devs.GetOwnerReferences()
		assert.Len(t, refs, 1)
		assert.Equal(t, "Node", refs[0].Kind)
		assert.Equal(t, nd.UID, refs[0].UID)
	})

	t.Run("non-controller references of other kinds are left alone", func(t *testing.T) {
		devs := &workercore.Devices{ObjectMeta: meta.ObjectMeta{
			Name: "node-0",
			OwnerReferences: []meta.OwnerReference{
				{
					APIVersion: "nfd.k8s-sigs.io/v1alpha1",
					Kind:       "NodeFeature",
					Name:       "node-0",
					UID:        "uid-nodefeature",
					Controller: ptr.To(true),
				},
				{
					APIVersion: "apps/v1",
					Kind:       "DaemonSet",
					Name:       "device-manager",
					UID:        "uid-daemonset",
				},
			},
		}}

		controlOnNodeWithoutBlock(devs, nd)

		refs := devs.GetOwnerReferences()
		assert.Len(t, refs, 2, "the foreign controller is retired, the plain reference kept")
		assert.Equal(t, "DaemonSet", refs[0].Kind)
		assert.Equal(t, "Node", refs[1].Kind)
		assert.True(t, ptr.Deref(refs[1].Controller, false))
	})
}

var errDetectorPass = errors.New("pass panicked")

// scriptedPass is one answer a manufacturer's library gives: the hardware it saw, or the failure it
// raised instead. A pass that saw nothing and a pass that failed are different answers, which is what
// the cases below are about.
type scriptedPass struct {
	groups device.DevicesGroupList
	err    error
}

// scriptedDetector answers each pass with the next entry of its script and repeats the last entry once
// the script runs out, so a case says what one manufacturer's library did round by round. An empty
// monitor script mirrors the detect one — hardware that answers both questions the same way.
//
// Each pass also announces itself on a channel, which is what lets a case about the loop wait for the
// round it is about instead of sleeping for as long as one should take. A sleep would decide the case on
// the runner's load: a negative assertion made before the loop has run at all passes for the wrong
// reason.
type scriptedDetector struct {
	name    string
	detect  []scriptedPass
	monitor []scriptedPass

	detectCalls  atomic.Int64
	monitorCalls atomic.Int64
	detected     chan struct{}
	monitored    chan struct{}
}

// newScriptedDetector builds one with its announcements buffered deeply enough that no pass ever waits
// for a reader and none is lost before one arrives.
func newScriptedDetector(name string, detect, monitor []scriptedPass) *scriptedDetector {
	return &scriptedDetector{
		name:      name,
		detect:    detect,
		monitor:   monitor,
		detected:  make(chan struct{}, 64),
		monitored: make(chan struct{}, 64),
	}
}

func (f *scriptedDetector) Name() string {
	return f.name
}

func (f *scriptedDetector) DetectAccelerator(bool) (device.DevicesGroupList, error) {
	p := scriptedAnswer(f.detect, &f.detectCalls)
	announce(f.detected)
	return p.groups, p.err
}

func (f *scriptedDetector) MonitorAccelerator(bool) (device.MetricsGroupList, error) {
	script := f.monitor
	if len(script) == 0 {
		script = f.detect
	}
	p := scriptedAnswer(script, &f.monitorCalls)
	announce(f.monitored)
	if p.err != nil {
		return nil, p.err
	}
	return metricsOf(p.groups), nil
}

// scriptedAnswer returns the entry this pass is due, counting the call.
func scriptedAnswer(script []scriptedPass, calls *atomic.Int64) scriptedPass {
	if len(script) == 0 {
		return scriptedPass{}
	}
	i := int(calls.Add(1)) - 1
	if i >= len(script) {
		i = len(script) - 1
	}
	return script[i]
}

// announce records that a pass ran, and never blocks the pass to do it: a case that stopped reading has
// finished with the loop, and a full channel is not its failure.
func announce(ch chan struct{}) {
	if ch == nil {
		return
	}
	select {
	case ch <- struct{}{}:
	default:
	}
}

// awaitPasses waits for n passes of one kind to have started, so what a case asserts afterwards rests
// on the loop having got there rather than on how long the case waited.
func awaitPasses(t *testing.T, ch chan struct{}, n int, kind string) {
	t.Helper()

	for i := range n {
		select {
		case <-ch:
		case <-time.After(detectorTimeout):
			t.Fatalf("%d of %d %s passes ran", i, n, kind)
		}
	}
}

// groupsFixture is one manufacturer's detected hardware, named by its accelerators.
func groupsFixture(manufacturer string, deviceIDs ...string) device.DevicesGroupList {
	accelerators := make([]device.Accelerator, 0, len(deviceIDs))
	for i := range deviceIDs {
		accelerators = append(accelerators, device.Accelerator{ID: deviceIDs[i], Index: uint32(i)})
	}
	return device.DevicesGroupList{{
		Manufacturer: manufacturer,
		ID:           manufacturer + "-group-0",
		Accelerators: accelerators,
	}}
}

// metricsOf is the monitor pass's view of the same hardware, so a case declares its devices once and
// both passes agree on which of them exist — which is what the re-detect trigger compares.
func metricsOf(groups device.DevicesGroupList) device.MetricsGroupList {
	out := make(device.MetricsGroupList, 0, len(groups))
	for i := range groups {
		accelerators := make([]device.AcceleratorMetrics, 0, len(groups[i].Accelerators))
		for j := range groups[i].Accelerators {
			accelerators = append(accelerators, device.AcceleratorMetrics{
				ID: groups[i].Accelerators[j].ID,
			})
		}
		out = append(out, device.MetricsGroup{
			Manufacturer: groups[i].Manufacturer,
			Accelerators: accelerators,
		})
	}
	return out
}

// detectRound is what one detect pass must report: the merged groups, and the manufacturers whose
// pass could not measure theirs.
type detectRound struct {
	groups     device.DevicesGroupList
	unmeasured []string
}

// TestDetectAcceleratorFailedPass pins the difference between a manufacturer whose pass FAILED and one
// that HAS no devices. Only the second is evidence about the hardware: a detector answers an absent
// driver or an empty bus with an empty list and no error, so an error means the pass could not measure
// — and reporting nothing for it would tell the allocator the manufacturer was undetected, retire its
// device-plugin sockets and strip the node of that family's capacity keys.
func TestDetectAcceleratorFailedPass(t *testing.T) {
	testCases := []struct {
		name      string
		detectors []device.Detector
		// expected is what each successive pass must report, one entry per round.
		expected []detectRound
	}{
		{
			name: "a pass that fails after a successful one reports what was last detected",
			detectors: []device.Detector{&scriptedDetector{name: "alpha", detect: []scriptedPass{
				{groups: groupsFixture("alpha", "dev-0")},
				{err: errDetectorPass},
			}}},
			expected: []detectRound{
				{groups: groupsFixture("alpha", "dev-0")},
				{groups: groupsFixture("alpha", "dev-0"), unmeasured: []string{"alpha"}},
			},
		},
		{
			name: "a pass that has never succeeded reports nothing",
			detectors: []device.Detector{&scriptedDetector{name: "alpha", detect: []scriptedPass{
				{err: errDetectorPass},
			}}},
			expected: []detectRound{
				{unmeasured: []string{"alpha"}},
				{unmeasured: []string{"alpha"}},
			},
		},
		{
			// The one case where a manufacturer must disappear: it answered, and its answer was that
			// it holds nothing. Whatever was held for it is stale from that point on, and a later
			// failure must not resurrect a card that was pulled.
			name: "a pass that ran and found nothing drops what was last detected",
			detectors: []device.Detector{&scriptedDetector{name: "alpha", detect: []scriptedPass{
				{groups: groupsFixture("alpha", "dev-0")},
				{},
				{err: errDetectorPass},
			}}},
			expected: []detectRound{
				{groups: groupsFixture("alpha", "dev-0")},
				{},
				{unmeasured: []string{"alpha"}},
			},
		},
		{
			name: "a manufacturer that failed neither shadows nor is shadowed by one that answered",
			detectors: []device.Detector{
				&scriptedDetector{name: "alpha", detect: []scriptedPass{
					{groups: groupsFixture("alpha", "dev-0")},
					{err: errDetectorPass},
				}},
				&scriptedDetector{name: "beta", detect: []scriptedPass{
					{groups: groupsFixture("beta", "dev-0")},
				}},
			},
			expected: []detectRound{
				{groups: append(groupsFixture("alpha", "dev-0"), groupsFixture("beta", "dev-0")...)},
				{
					groups:     append(groupsFixture("alpha", "dev-0"), groupsFixture("beta", "dev-0")...),
					unmeasured: []string{"alpha"},
				},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			d := &Detector{detectors: tc.detectors}

			for i := range tc.expected {
				grpList, unmeasured := d.DetectAccelerator(context.Background())
				assert.Equal(t, tc.expected[i].groups, grpList, "round %d groups", i+1)
				assert.Equal(t, sets.New(tc.expected[i].unmeasured...), unmeasured,
					"round %d unmeasured", i+1)
			}
		})
	}
}

// TestMonitorAcceleratorUnmeasured pins the monitor pass's half of the same distinction. A sample is
// only worth what its timestamp claims, so a manufacturer that could not be measured is absent from
// the result rather than carried over from the last tick — and named, which is what keeps its absence
// from reading as accelerators that went away.
func TestMonitorAcceleratorUnmeasured(t *testing.T) {
	testCases := []struct {
		name      string
		detectors []device.Detector
		// expectedMeasured is the manufacturers the sample must carry, in order.
		expectedMeasured []string
		// expectedUnmeasured is the manufacturers the pass must name as unmeasurable.
		expectedUnmeasured []string
	}{
		{
			name: "a pass that fails names its manufacturer and samples nothing for it",
			detectors: []device.Detector{
				&scriptedDetector{name: "alpha", monitor: []scriptedPass{{err: errDetectorPass}}},
				&scriptedDetector{name: "beta", monitor: []scriptedPass{
					{groups: groupsFixture("beta", "dev-0")},
				}},
			},
			expectedMeasured:   []string{"beta"},
			expectedUnmeasured: []string{"alpha"},
		},
		{
			// It ran, and what it measured is that nothing is there. Nothing to name.
			name: "a pass that measured nothing is not a manufacturer that could not be measured",
			detectors: []device.Detector{
				&scriptedDetector{name: "alpha", monitor: []scriptedPass{{}}},
			},
			expectedMeasured:   []string{},
			expectedUnmeasured: nil,
		},
		{
			name: "a pass that fails after measuring does not report the sample it took before",
			detectors: []device.Detector{
				&scriptedDetector{name: "alpha", monitor: []scriptedPass{
					{groups: groupsFixture("alpha", "dev-0")},
					{err: errDetectorPass},
				}},
			},
			expectedMeasured:   []string{},
			expectedUnmeasured: []string{"alpha"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			d := &Detector{detectors: tc.detectors}

			var (
				grpList    device.MetricsGroupList
				unmeasured sets.Set[string]
			)
			// The last case's script only reaches its failing entry on the second pass.
			for range 2 {
				grpList, unmeasured = d.MonitorAccelerator(context.Background())
			}

			measured := make([]string, 0, len(grpList))
			for i := range grpList {
				measured = append(measured, grpList[i].Manufacturer)
			}
			assert.Equal(t, tc.expectedMeasured, measured)
			assert.Equal(t, sets.New(tc.expectedUnmeasured...), unmeasured)
		})
	}
}

// TestMeasuredDeviceKeys pins which detected devices a monitor pass's result is compared against:
// those of the manufacturers it could measure, and no others. The keys of a manufacturer it could not
// measure are dropped from the comparison — they are missing from its result for a reason that says
// nothing about the hardware.
func TestMeasuredDeviceKeys(t *testing.T) {
	keys := sets.New(
		_DeviceKey{Manufacturer: "alpha", ID: "dev-0"},
		_DeviceKey{Manufacturer: "alpha", ID: "dev-1"},
		_DeviceKey{Manufacturer: "beta", ID: "dev-0"},
	)

	testCases := []struct {
		name       string
		unmeasured sets.Set[string]
		expected   sets.Set[_DeviceKey]
	}{
		{
			name:       "every manufacturer measured leaves the comparison whole",
			unmeasured: sets.New[string](),
			expected:   keys,
		},
		{
			name:       "a manufacturer that could not be measured takes its keys out",
			unmeasured: sets.New("alpha"),
			expected:   sets.New(_DeviceKey{Manufacturer: "beta", ID: "dev-0"}),
		},
		{
			name:       "a manufacturer nothing was detected for takes nothing out",
			unmeasured: sets.New("gamma"),
			expected:   keys,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, measuredDeviceKeys(keys, tc.unmeasured))
		})
	}
}

// detectorTimeout bounds every wait below, so a loop that never gets where a case needs it fails the
// case instead of stalling the suite.
const detectorTimeout = 10 * time.Second

// TestStartHoldsBackAFirstPassThatDetectedNothing pins what a device manager asked for exactly one
// manufacturer does before that manufacturer has ever answered. Its DaemonSet is scheduled by that
// manufacturer's PCI vendor label, so the hardware is there and the software is not yet: the round is
// held back and repeated, rather than publishing and reporting a node with no accelerators. Which is
// also what --no-fast-failed turns off — and what the code claimed to do instead was quit.
func TestStartHoldsBackAFirstPassThatDetectedNothing(t *testing.T) {
	const manufacturer = "alpha"

	testCases := []struct {
		name         string
		noFastFailed bool
		// publishes is whether the empty result reaches the allocator.
		publishes bool
		// keepsDetecting is whether the loop runs the detect round again rather than settling into
		// monitoring what it did not find.
		keepsDetecting bool
	}{
		{
			name:           "a first pass that detected nothing is held back and repeated",
			noFastFailed:   false,
			publishes:      false,
			keepsDetecting: true,
		},
		{
			name:           "--no-fast-failed publishes it like any other result",
			noFastFailed:   true,
			publishes:      true,
			keepsDetecting: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			detector := newScriptedDetector(manufacturer, []scriptedPass{{}}, nil)
			publishedCh := make(chan sets.Set[string], 8)
			d := &Detector{
				manufacturers:           sets.New(manufacturer),
				noFastFailed:            tc.noFastFailed,
				detectors:               []device.Detector{detector},
				monitorPeriod:           10 * time.Millisecond,
				detectedManufacturersCh: publishedCh,
			}
			// The monitor loop also compares the host's network interfaces with the ones the last
			// report recorded, and the report here never records any: no node is configured, so it
			// fails before reading them. On linux, where the read succeeds, that comparison alone
			// would send the loop back to detecting. Seed the record with what the host has now, so
			// whether the loop detects again turns on the accelerator result alone.
			if interfaces, err := DetectInterfaces(); err == nil {
				d.reportedInterfaces = interfaces
				d.reportedInterfacesKnown = true
			}

			t.Setenv("KUBERNETES_NODE_NAME", "")
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				defer close(done)
				_ = d.Start(ctx)
			}()
			t.Cleanup(func() {
				cancel()
				<-done
			})

			if tc.keepsDetecting {
				// A second detect pass proves the round was repeated, and that the first one is over:
				// the loop is sequential, so anything the first round was going to publish is in the
				// channel by the time the second one starts.
				awaitPasses(t, detector.detected, 2, "detect")
			} else {
				// Two monitor ticks prove the round finished and the loop settled into monitoring what
				// it did not find, rather than going back to detecting.
				awaitPasses(t, detector.detected, 1, "detect")
				awaitPasses(t, detector.monitored, 2, "monitor")
			}

			var published bool
			select {
			case set := <-publishedCh:
				published = true
				assert.Empty(t, set.UnsortedList(), "nothing was detected, so nothing can be published")
			default:
			}
			assert.Equal(t, tc.publishes, published)

			calls := detector.detectCalls.Load()
			if tc.keepsDetecting {
				assert.Greater(t, calls, int64(1),
					"the round must be repeated while the manufacturer has not answered")
			} else {
				assert.Equal(t, int64(1), calls,
					"a published result is monitored, not detected again")
			}
		})
	}
}

// TestStartKeepsAFailedManufacturerPublished is the consequence that matters, through the loop that
// draws it: the set published on detectedManufacturersCh is what the allocator reads as detected, and
// a manufacturer missing from it has its allocator stopped and its sockets retired. A detect pass that
// failed must not cost that, so the manufacturer stays published while its passes keep failing.
func TestStartKeepsAFailedManufacturerPublished(t *testing.T) {
	const manufacturer = "alpha"

	publishedCh := make(chan sets.Set[string], 8)
	d := &Detector{
		manufacturers: sets.New(manufacturer),
		detectors: []device.Detector{newScriptedDetector(manufacturer,
			// Detected once, then failing for good.
			[]scriptedPass{
				{groups: groupsFixture(manufacturer, "dev-0")},
				{err: errDetectorPass},
			},
			// Monitoring keeps working, which is what takes the loop round again.
			[]scriptedPass{{groups: groupsFixture(manufacturer, "dev-0")}},
		)},
		monitorPeriod:           10 * time.Millisecond,
		detectedManufacturersCh: publishedCh,
	}

	t.Setenv("KUBERNETES_NODE_NAME", "")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		// NB: reporting devices fails without KUBERNETES_NODE_NAME and a loopback client, which the
		// detector logs and tolerates — and which keeps this loop detecting every period.
		_ = d.Start(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	// The first round detects; every round after it fails.
	for round := 1; round <= 3; round++ {
		select {
		case published := <-publishedCh:
			assert.True(t, published.Has(manufacturer),
				"round %d must publish the manufacturer, got %v", round, published.UnsortedList())
		case <-time.After(detectorTimeout):
			t.Fatalf("round %d published nothing", round)
		}
	}
}

// TestStartDetectsAgainAfterAFailedPass pins that reporting a manufacturer as it was last detected is
// a substitution the loop comes back from, not one it settles on: while a pass keeps failing, the
// loop keeps detecting, so the failure keeps being reported instead of being logged once and then
// looking healthy.
//
// The monitor pass here measures the card once and nothing after, so it is what takes the loop from
// the round that detected to the round that fails, and then has nothing to say — which leaves the
// failed detect pass as the only reason left to detect again.
func TestStartDetectsAgainAfterAFailedPass(t *testing.T) {
	const manufacturer = "alpha"

	publishedCh := make(chan sets.Set[string], 8)
	d := &Detector{
		manufacturers: sets.New(manufacturer),
		detectors: []device.Detector{newScriptedDetector(manufacturer,
			[]scriptedPass{
				{groups: groupsFixture(manufacturer, "dev-0")},
				{err: errDetectorPass},
			},
			[]scriptedPass{
				{groups: groupsFixture(manufacturer, "dev-0")},
				{},
			},
		)},
		monitorPeriod:           10 * time.Millisecond,
		detectedManufacturersCh: publishedCh,
	}

	t.Setenv("KUBERNETES_NODE_NAME", "")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = d.Start(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	for round := 1; round <= 3; round++ {
		select {
		case <-publishedCh:
		case <-time.After(detectorTimeout):
			t.Fatalf("round %d never came: the loop settled on a substituted result", round)
		}
	}
}

func writeTempMockSpec(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "mock-devices.yaml")
	require.NoError(t, os.WriteFile(p, []byte(content), 0o600))
	return p
}

func atomicRewriteMockSpec(t *testing.T, path, content string) {
	t.Helper()
	tmp := path + ".next"
	require.NoError(t, os.WriteFile(tmp, []byte(content), 0o600))
	require.NoError(t, os.Rename(tmp, path))
}

func configureFakeLoopbackClient(t *testing.T, node *core.Node, extra ...workercore.Devices) *kubefake.Clientset {
	t.Helper()
	require.Nil(t, system.LoopbackKubeClient.Get())
	cli := kubefake.NewSimpleClientset(node)
	for i := range extra {
		_, err := cli.WorkerV1alpha1().Devices().Create(context.Background(), &extra[i], meta.CreateOptions{})
		require.NoError(t, err)
	}
	system.LoopbackKubeClient.Configure(cli)
	t.Cleanup(func() {
		system.LoopbackKubeClient = varx.Once[kubernetes.Interface]{}
	})
	return cli
}

func TestOptions_MockDevicesFile(t *testing.T) {
	validSpec := writeTempMockSpec(t, "preset: nvidia-h100\ncount: 2\n")
	invalidSpec := writeTempMockSpec(t, "preset: unknown-preset\n")
	missingSpec := filepath.Join(t.TempDir(), "missing.yaml")

	cases := []struct {
		name        string
		envVal      string
		args        []string
		wantErr     string
		wantMockSet bool
		wantPath    string
	}{
		{
			name:        "default disabled when env and flag are unset",
			wantMockSet: false,
		},
		{
			name:        "env var activates mock mode when flag is omitted",
			envVal:      validSpec,
			wantMockSet: true,
			wantPath:    validSpec,
		},
		{
			name:        "cli flag overrides invalid env var",
			envVal:      missingSpec,
			args:        []string{"--mock-devices-file=" + validSpec},
			wantMockSet: true,
			wantPath:    validSpec,
		},
		{
			name:        "explicit empty cli flag disables mock mode set in env",
			envVal:      validSpec,
			args:        []string{"--mock-devices-file="},
			wantMockSet: false,
		},
		{
			name:    "missing mock file fails validation",
			args:    []string{"--mock-devices-file=" + missingSpec},
			wantErr: "--mock-devices-file",
		},
		{
			name:    "invalid mock schema fails validation",
			args:    []string{"--mock-devices-file=" + invalidSpec},
			wantErr: "--mock-devices-file",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(MockDevicesFileEnv, tc.envVal)
			opts := NewOptions()
			fs := pflag.NewFlagSet("detector-test", pflag.ContinueOnError)
			opts.AddFlags(fs)
			require.NoError(t, fs.Parse(tc.args))

			err := opts.Validate(context.Background())
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)

			cfg, err := opts.Complete(context.Background())
			require.NoError(t, err)
			if !tc.wantMockSet {
				assert.Empty(t, cfg.MockDevicesFile)
				assert.Nil(t, cfg.MockSpecStore)
				det, applyErr := cfg.Apply(context.Background())
				require.NoError(t, applyErr)
				assert.Nil(t, det.mockSpecStore)
				return
			}

			assert.Equal(t, tc.wantPath, cfg.MockDevicesFile)
			require.NotNil(t, cfg.MockSpecStore)
			assert.Equal(t, tc.wantPath, cfg.MockSpecStore.Path())
		})
	}
}

func TestReportDevices_MockAnnotationBoundary(t *testing.T) {
	const nodeName = "node-mock-boundary"
	node := &core.Node{
		ObjectMeta: meta.ObjectMeta{
			Name: nodeName,
			UID:  types.UID("uid-" + nodeName),
			Labels: map[string]string{
				core.LabelOSStable:   "linux",
				core.LabelArchStable: "amd64",
			},
		},
	}
	specPath := writeTempMockSpec(t, "preset: nvidia-h100\ncount: 1\n")

	cases := []struct {
		name             string
		mockEnabled      bool
		existing         *workercore.Devices
		wantMockAnno     bool
		wantPreservedKey string
		wantPreservedVal string
	}{
		{
			name:         "default disabled creates Devices without mock annotation",
			mockEnabled:  false,
			wantMockAnno: false,
		},
		{
			name:        "default disabled updates existing Devices without stamping mock annotation",
			mockEnabled: false,
			existing: &workercore.Devices{
				ObjectMeta: meta.ObjectMeta{
					Name:        nodeName,
					Annotations: map[string]string{"example.com/keep": "yes"},
				},
			},
			wantMockAnno:     false,
			wantPreservedKey: "example.com/keep",
			wantPreservedVal: "yes",
		},
		{
			name:        "default disabled removes stale mock annotation while preserving unrelated annotations",
			mockEnabled: false,
			existing: &workercore.Devices{
				ObjectMeta: meta.ObjectMeta{
					Name: nodeName,
					Annotations: map[string]string{
						MockDevicesAnnotationKey: "true",
						"example.com/keep":       "yes",
					},
				},
			},
			wantMockAnno:     false,
			wantPreservedKey: "example.com/keep",
			wantPreservedVal: "yes",
		},
		{
			name:         "mock enabled creates Devices with mock annotation true",
			mockEnabled:  true,
			wantMockAnno: true,
		},
		{
			name:        "mock enabled updates existing Devices stamping mock annotation and preserving others",
			mockEnabled: true,
			existing: &workercore.Devices{
				ObjectMeta: meta.ObjectMeta{
					Name:        nodeName,
					Annotations: map[string]string{"example.com/keep": "yes"},
				},
			},
			wantMockAnno:     true,
			wantPreservedKey: "example.com/keep",
			wantPreservedVal: "yes",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("KUBERNETES_NODE_NAME", nodeName)
			var extra []workercore.Devices
			if tc.existing != nil {
				extra = append(extra, *tc.existing.DeepCopy())
			}
			cli := configureFakeLoopbackClient(t, node, extra...)

			var d *Detector
			if tc.mockEnabled {
				var err error
				d, err = New(&Config{
					Manufacturers:   sets.New("nvidia"),
					MonitorPeriod:   time.Hour,
					MockDevicesFile: specPath,
				})
				require.NoError(t, err)
			} else {
				d = &Detector{
					manufacturers:           sets.New("nvidia"),
					detectors:               []device.Detector{newScriptedDetector("nvidia", []scriptedPass{{groups: groupsFixture("nvidia", "gpu-0")}}, nil)},
					reportedInterfacesKnown: true,
				}
			}

			grps, _ := d.DetectAccelerator(context.Background())
			require.NoError(t, d.reportDevices(context.Background(), grps))

			stored, err := cli.WorkerV1alpha1().Devices().Get(context.Background(), nodeName, meta.GetOptions{})
			require.NoError(t, err)
			if tc.wantMockAnno {
				assert.Equal(t, "true", stored.Annotations[MockDevicesAnnotationKey])
				// Verify second unchanged alignment skips API write.
				alignment := devicesAlignment{
					expected:       stored.DeepCopy(),
					node:           node,
					labels:         stored.Labels,
					annotations:    map[string]string{MockDevicesAnnotationKey: "true"},
					manufacturers:  sets.New("nvidia"),
					syncInterfaces: true,
				}
				_, skip, applyErr := alignment.apply(stored.DeepCopy())
				require.NoError(t, applyErr)
				assert.True(t, skip, "unchanged mock annotation must not trigger another write")
			} else {
				assert.NotContains(t, stored.Annotations, MockDevicesAnnotationKey)
			}
			if tc.wantPreservedKey != "" {
				assert.Equal(t, tc.wantPreservedVal, stored.Annotations[tc.wantPreservedKey])
			}
		})
	}
}

// TestReportDevices_RDMAExternalOwnerLabel pins the external-owner key against the whole pass it
// travels: the mock verbs inventory, the snapshot the round refreshed from it, and the NodeFeature
// the pass writes. The EFA-only shape is the one the key exists for — no interface record names the
// device, so no other RDMA key is published — and the second phase is the failed-read contract: the
// key is removed rather than computed from the devices a failed pass retained, so a stale `true`
// never outlives the read that stopped supporting it.
func TestReportDevices_RDMAExternalOwnerLabel(t *testing.T) {
	const nodeName = "node-rdma-external"
	t.Setenv("KUBERNETES_NODE_NAME", nodeName)

	node := &core.Node{
		ObjectMeta: meta.ObjectMeta{
			Name: nodeName,
			UID:  types.UID("uid-" + nodeName),
			Labels: map[string]string{
				core.LabelOSStable:   "linux",
				core.LabelArchStable: "amd64",
			},
		},
	}
	cli := configureFakeLoopbackClient(t, node)

	specPath := writeTempMockSpec(t, `
manufacturers:
  nvidia:
    preset: nvidia-h100
    count: 1
rdmaDevices:
  - name: efa_0
    driver: efa
    pciBusId: "0000:20:00.0"
`)
	d, err := New(&Config{
		Manufacturers:   sets.New("nvidia"),
		MonitorPeriod:   time.Hour,
		MockDevicesFile: specPath,
	})
	require.NoError(t, err)

	// The round's own order: the inventory is folded into the snapshot before the pass reports.
	d.DetectRDMAInterfaces(context.Background())
	grps, _ := d.DetectAccelerator(context.Background())
	require.NoError(t, d.reportDevices(context.Background(), grps))

	nfName := nodeName + "-gpustack-device-manager"
	nf, err := cli.NfdV1alpha1().NodeFeatures(kuberess.SystemNamespaceName).Get(
		context.Background(), nfName, meta.GetOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, "true", nf.Spec.Labels[nodefeature.NodeRDMAExternalLabelKey],
		"an externally owned device publishes its key through the pass")
	assert.NotContains(t, nf.Spec.Labels, nodefeature.NodeRDMACapableLabelKey,
		"no interface names the EFA device, so no other RDMA key is published")

	// The read fails. The snapshot retains the devices but is no longer complete, and a pass that
	// could not read the inventory must not keep publishing the key they used to support.
	atomicRewriteMockSpec(t, specPath, `
manufacturers:
  nvidia:
    preset: nvidia-h100
    count: 1
rdmaError: simulated unreadable RDMA class
`)
	d.DetectRDMAInterfaces(context.Background())
	require.NoError(t, d.reportDevices(context.Background(), grps))

	nf, err = cli.NfdV1alpha1().NodeFeatures(kuberess.SystemNamespaceName).Get(
		context.Background(), nfName, meta.GetOptions{},
	)
	require.NoError(t, err)
	assert.NotContains(t, nf.Spec.Labels, nodefeature.NodeRDMAExternalLabelKey,
		"a failed inventory read removes the key rather than keeping a stale one")
}

// TestReportDevices_RDMACountPreservedOnTransientVerbsError verifies that a transient verbs read
// failure neither drops a previously published feature.gpustack.ai/rdma.count nor overreports an
// external-only node by falling back to interfaces alone.
func TestReportDevices_RDMACountPreservedOnTransientVerbsError(t *testing.T) {
	const nodeName = "node-rdma-count-transient"
	t.Setenv("KUBERNETES_NODE_NAME", nodeName)

	node := &core.Node{
		ObjectMeta: meta.ObjectMeta{
			Name: nodeName,
			UID:  types.UID("uid-" + nodeName),
			Labels: map[string]string{
				core.LabelOSStable:   "linux",
				core.LabelArchStable: "amd64",
			},
		},
	}
	cli := configureFakeLoopbackClient(t, node)

	specPath := writeTempMockSpec(t, `
manufacturers:
  nvidia:
    preset: nvidia-h100
    count: 1
rdmaDevices:
  - name: hrn5_0
    driver: hrn5_core
    ports:
      - number: 1
        state: ACTIVE
        physicalState: LinkUp
  - name: hrn5_1
    driver: hrn5_core
    ports:
      - number: 1
        state: ACTIVE
        physicalState: LinkUp
`)
	d, err := New(&Config{
		Manufacturers:   sets.New("nvidia"),
		MonitorPeriod:   time.Hour,
		MockDevicesFile: specPath,
	})
	require.NoError(t, err)

	d.DetectRDMAInterfaces(context.Background())
	grps, _ := d.DetectAccelerator(context.Background())
	require.NoError(t, d.reportDevices(context.Background(), grps))

	nfName := nodeName + "-gpustack-device-manager"
	nf, err := cli.NfdV1alpha1().NodeFeatures(kuberess.SystemNamespaceName).Get(
		context.Background(), nfName, meta.GetOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, "2", nf.Spec.Labels[nodefeature.NodeRDMACountLabelKey])

	// Simulate transient verbs enumeration failure while interface enumeration still succeeds.
	atomicRewriteMockSpec(t, specPath, `
manufacturers:
  nvidia:
    preset: nvidia-h100
    count: 1
rdmaError: simulated transient verbs error
`)
	d.DetectRDMAInterfaces(context.Background())
	require.NoError(t, d.reportDevices(context.Background(), grps))

	nf, err = cli.NfdV1alpha1().NodeFeatures(kuberess.SystemNamespaceName).Get(
		context.Background(), nfName, meta.GetOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, "2", nf.Spec.Labels[nodefeature.NodeRDMACountLabelKey],
		"transient verbs read failure must preserve the last complete rdma.count")
}

func TestStart_MockDetectorLoopAndHotReload(t *testing.T) {
	const nodeName = "node-mock-loop"
	t.Setenv("KUBERNETES_NODE_NAME", nodeName)

	node := &core.Node{
		ObjectMeta: meta.ObjectMeta{
			Name: nodeName,
			UID:  types.UID("uid-" + nodeName),
			Labels: map[string]string{
				core.LabelOSStable:   "linux",
				core.LabelArchStable: "amd64",
			},
		},
	}
	cli := configureFakeLoopbackClient(t, node)

	initialYAML := `
manufacturers:
  nvidia:
    preset: nvidia-h100
    count: 2
interfaces:
  - name: eth-rdma0
    bus: pci
    pciBusId: "0000:10:00.0"
    numaAffinity: "0"
    mtu: 9000
    up: true
    rdma: true
    rdmaDevice: mlx5_0
    link:
      state: OK
rdmaDevices:
  - name: mlx5_0
    driver: mlx5_core
    pciBusId: "0000:10:00.0"
    numaAffinity: "0"
    ports:
      - number: 1
        netDevs: ["eth-rdma0"]
        linkLayer: InfiniBand
        state: ACTIVE
        physicalState: LinkUp
`
	specPath := writeTempMockSpec(t, initialYAML)

	publishedCh := make(chan sets.Set[string], 16)
	d, err := New(&Config{
		Manufacturers:           sets.New("nvidia"),
		MonitorPeriod:           15 * time.Millisecond,
		MockDevicesFile:         specPath,
		DetectedManufacturersCh: publishedCh,
	})
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = d.Start(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	// 1. Initial healthy detection, NodeFeature + Devices creation, RDMA + Monitor snapshots.
	select {
	case published := <-publishedCh:
		assert.Equal(t, sets.New("nvidia"), published)
	case <-time.After(detectorTimeout):
		t.Fatal("timed out waiting for initial mock manufacturer publication")
	}

	require.Eventually(t, func() bool {
		devs, getErr := cli.WorkerV1alpha1().Devices().Get(ctx, nodeName, meta.GetOptions{})
		return getErr == nil && len(devs.Spec.Groups) == 1 && len(devs.Spec.Groups[0].Accelerators) == 2 &&
			d.MonitorSnapshot() != nil
	}, detectorTimeout, 10*time.Millisecond)

	nf, err := cli.NfdV1alpha1().NodeFeatures(kuberess.SystemNamespaceName).Get(
		ctx, nodeName+"-gpustack-device-manager", meta.GetOptions{},
	)
	require.NoError(t, err)
	assert.Equal(t, "true", nf.Spec.Labels[nodefeature.NodeRDMACapableLabelKey])

	devs, err := cli.WorkerV1alpha1().Devices().Get(ctx, nodeName, meta.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "true", devs.Annotations[MockDevicesAnnotationKey])
	require.Len(t, devs.Spec.Interfaces, 1)
	assert.Equal(t, "eth-rdma0", devs.Spec.Interfaces[0].Name)

	rdmaSnap := d.RDMAInterfaceSnapshot()
	require.NotNil(t, rdmaSnap)
	assert.True(t, rdmaSnap.Complete)
	require.Len(t, rdmaSnap.Devices, 1)
	assert.Equal(t, "mlx5_0", rdmaSnap.Devices[0].Name)

	card0ID := devs.Spec.Groups[0].Accelerators[0].ID
	card1ID := devs.Spec.Groups[0].Accelerators[1].ID

	// 2. Hot-reload: card 0 becomes unqueryable while card 1 stays ok.
	// Card 0 must be retained in-place with Status.Unhealthy=true and sibling card 1 keeps Index=1.
	atomicRewriteMockSpec(t, specPath, `
manufacturers:
  nvidia:
    preset: nvidia-h100
    count: 2
    cardOverrides:
      0:
        queryState: unqueryable
`)
	require.Eventually(t, func() bool {
		cur, getErr := cli.WorkerV1alpha1().Devices().Get(ctx, nodeName, meta.GetOptions{})
		if getErr != nil || len(cur.Spec.Groups) != 1 || len(cur.Spec.Groups[0].Accelerators) != 2 {
			return false
		}
		acc := cur.Spec.Groups[0].Accelerators
		return acc[0].ID == card0ID && acc[0].Index == 0 && acc[0].Status.Unhealthy &&
			acc[1].ID == card1ID && acc[1].Index == 1 && !acc[1].Status.Unhealthy &&
			len(cur.Spec.Interfaces) == 0
	}, detectorTimeout, 10*time.Millisecond)

	// 3. Hot-reload: totalFailure=true preserves lastDetected and keeps nvidia published.
	for len(publishedCh) > 0 {
		<-publishedCh
	}
	atomicRewriteMockSpec(t, specPath, `
manufacturers:
  nvidia:
    preset: nvidia-h100
    count: 2
    fault:
      totalFailure: true
`)
	// Wait for at least two fresh detect rounds under totalFailure and confirm Devices is preserved.
	for range 2 {
		select {
		case published := <-publishedCh:
			assert.True(t, published.Has("nvidia"), "totalFailure must preserve lastDetected manufacturer")
		case <-time.After(detectorTimeout):
			t.Fatal("timed out waiting for re-detect pass during totalFailure")
		}
	}
	devsDuringFailure, err := cli.WorkerV1alpha1().Devices().Get(ctx, nodeName, meta.GetOptions{})
	require.NoError(t, err)
	require.Len(t, devsDuringFailure.Spec.Groups, 1)
	assert.Len(t, devsDuringFailure.Spec.Groups[0].Accelerators, 2)

	// 4. Hot-reload: recovery clears Unhealthy on card 0.
	atomicRewriteMockSpec(t, specPath, `
manufacturers:
  nvidia:
    preset: nvidia-h100
    count: 2
`)
	require.Eventually(t, func() bool {
		cur, getErr := cli.WorkerV1alpha1().Devices().Get(ctx, nodeName, meta.GetOptions{})
		if getErr != nil || len(cur.Spec.Groups) != 1 || len(cur.Spec.Groups[0].Accelerators) != 2 {
			return false
		}
		acc := cur.Spec.Groups[0].Accelerators
		return !acc[0].Status.Unhealthy && !acc[1].Status.Unhealthy
	}, detectorTimeout, 10*time.Millisecond)

	// 5. Hot-reload: clean shrink to 1 card prunes card 1.
	atomicRewriteMockSpec(t, specPath, `
manufacturers:
  nvidia:
    preset: nvidia-h100
    count: 1
`)
	require.Eventually(t, func() bool {
		cur, getErr := cli.WorkerV1alpha1().Devices().Get(ctx, nodeName, meta.GetOptions{})
		return getErr == nil && len(cur.Spec.Groups) == 1 &&
			len(cur.Spec.Groups[0].Accelerators) == 1 &&
			cur.Spec.Groups[0].Accelerators[0].ID == card0ID
	}, detectorTimeout, 10*time.Millisecond)
}

func TestMockDetector_LivePartitionProviderIntegration(t *testing.T) {
	const nodeName = "node-mock-mig"
	t.Setenv("KUBERNETES_NODE_NAME", nodeName)

	specPath := writeTempMockSpec(t, "preset: nvidia-h100-mig\ncount: 1\n")
	specStore, err := mockspec.NewStore(specPath)
	require.NoError(t, err)
	partStore := allocatormock.NewPartitionStore()

	d, err := New(&Config{
		Manufacturers:         sets.New("nvidia"),
		MonitorPeriod:         time.Hour,
		MockSpecStore:         specStore,
		MockPartitionProvider: partStore,
	})
	require.NoError(t, err)

	grps, unmeasured := d.DetectAccelerator(context.Background())
	require.Empty(t, unmeasured)
	require.Len(t, grps, 1)
	require.Len(t, grps[0].Accelerators, 1)
	grp := &grps[0]
	acc := &grp.Accelerators[0]
	require.NotEmpty(t, acc.Status.PhysicalSliced.Profiles)
	prof := acc.Status.PhysicalSliced.Profiles[0]

	// Reserve a live virtual partition via PartitionStore (simulating Allocator.ActuatePhysicalSliced).
	vp, rebound, err := partStore.Reserve("nvidia", "pod-uid-1", "main", grp, acc, prof.Name)
	require.NoError(t, err)
	assert.False(t, rebound)

	pod := podFixture("pod-uid-1", "ctr-1", "nvidia", []workercore.AcceleratorAllocation{{
		ID:                          acc.ID,
		Mode:                        workercore.DeviceAllocationModePartitioned,
		AllocatedPhysicalID:         vp.ID,
		AllocatedPhysicalProfile:    vp.Profile,
		AllocatedPhysicalPlacements: []workercore.AcceleratorPlacement{vp.Placement},
	}})
	d.podLister = func(context.Context) ([]core.Pod, error) {
		return []core.Pod{*pod}, nil
	}

	metricsGrps, monUnmeasured := d.MonitorAccelerator(context.Background())
	require.Empty(t, monUnmeasured)
	section := d.collectSlices(context.Background(), metricsGrps)
	require.NotNil(t, section)
	require.Len(t, section.Partitions, 1)
	assert.Equal(t, vp.ID, section.Partitions[0].ID)
	require.NotNil(t, section.Partitions[0].MemoryUsedMiB)
	assert.Equal(t, uint64(0), *section.Partitions[0].MemoryUsedMiB)
}

func TestDetectAndMonitorCLI_MockDevicesFile(t *testing.T) {
	specPath := writeTempMockSpec(t, `
presets:
  - preset: nvidia-h100
    count: 2
  - preset: amd-mi300x
    count: 1
`)
	missingPath := filepath.Join(t.TempDir(), "missing.yaml")

	t.Run("detect CLI command outputs valid DevicesGroupList YAML via flag", func(t *testing.T) {
		t.Setenv(MockDevicesFileEnv, "")
		cmd := NewDetectCommand()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs([]string{"--mock-devices-file", specPath})

		require.NoError(t, cmd.Execute())

		var groups device.DevicesGroupList
		require.NoError(t, yaml.Unmarshal(out.Bytes(), &groups))
		require.Len(t, groups, 2)
		assert.Equal(t, "amd", groups[0].Manufacturer)
		assert.Len(t, groups[0].Accelerators, 1)
		assert.Equal(t, "nvidia", groups[1].Manufacturer)
		assert.Len(t, groups[1].Accelerators, 2)
	})

	t.Run("monitor CLI command outputs valid MetricsGroupList YAML via env var", func(t *testing.T) {
		t.Setenv(MockDevicesFileEnv, specPath)
		cmd := NewMonitorCommand()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs([]string{"--manufacturer=nvidia"})

		require.NoError(t, cmd.Execute())

		var metrics device.MetricsGroupList
		require.NoError(t, yaml.Unmarshal(out.Bytes(), &metrics))
		require.Len(t, metrics, 1)
		assert.Equal(t, "nvidia", metrics[0].Manufacturer)
		assert.Len(t, metrics[0].Accelerators, 2)
	})

	t.Run("detect CLI command fails fast on missing mock file", func(t *testing.T) {
		t.Setenv(MockDevicesFileEnv, "")
		cmd := NewDetectCommand()
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs([]string{"--mock-devices-file", missingPath})

		err := cmd.Execute()
		require.Error(t, err)
		assert.ErrorContains(t, err, "--mock-devices-file")
	})
}

type confirmedEmptyScriptedDetector struct {
	*scriptedDetector
	confirmedEmpty atomic.Bool
}

func (f *confirmedEmptyScriptedDetector) ConfirmedEmpty() bool {
	return f.confirmedEmpty.Load()
}

func TestStart_ConfirmedEmptyDetector(t *testing.T) {
	const manufacturer = nodefeature.ManufacturerIntel

	testCases := []struct {
		name           string
		detect         []scriptedPass
		confirmedEmpty bool
		wantPublishes  bool
		wantKeepDetect bool
	}{
		{
			name:           "iGPU-only confirmed empty clears holdUntilFirstDetected on pass 1",
			detect:         []scriptedPass{{}},
			confirmedEmpty: true,
			wantPublishes:  true,
			wantKeepDetect: false,
		},
		{
			name:           "driver not ready keeps holdUntilFirstDetected and retries",
			detect:         []scriptedPass{{}},
			confirmedEmpty: false,
			wantPublishes:  false,
			wantKeepDetect: true,
		},
		{
			name:           "detect error keeps holdUntilFirstDetected even when confirmedEmpty flag is true",
			detect:         []scriptedPass{{err: errDetectorPass}},
			confirmedEmpty: true,
			wantPublishes:  false,
			wantKeepDetect: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			base := newScriptedDetector(manufacturer, tc.detect, []scriptedPass{{}})
			det := &confirmedEmptyScriptedDetector{scriptedDetector: base}
			det.confirmedEmpty.Store(tc.confirmedEmpty)

			publishedCh := make(chan sets.Set[string], 8)
			d := &Detector{
				manufacturers:           sets.New(manufacturer),
				noFastFailed:            false,
				detectors:               []device.Detector{det},
				monitorPeriod:           10 * time.Millisecond,
				detectedManufacturersCh: publishedCh,
			}
			if interfaces, err := DetectInterfaces(); err == nil {
				d.reportedInterfaces = interfaces
				d.reportedInterfacesKnown = true
			}

			t.Setenv("KUBERNETES_NODE_NAME", "")
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan struct{})
			go func() {
				defer close(done)
				_ = d.Start(ctx)
			}()
			t.Cleanup(func() {
				cancel()
				<-done
			})

			if tc.wantKeepDetect {
				awaitPasses(t, base.detected, 2, "detect")
			} else {
				awaitPasses(t, base.detected, 1, "detect")
				awaitPasses(t, base.monitored, 2, "monitor")
			}

			var published bool
			select {
			case set := <-publishedCh:
				published = true
				assert.Empty(t, set.UnsortedList())
			default:
			}
			assert.Equal(t, tc.wantPublishes, published)

			calls := base.detectCalls.Load()
			if tc.wantKeepDetect {
				assert.Greater(t, calls, int64(1))
			} else {
				assert.Equal(t, int64(1), calls)
			}
		})
	}
}

func TestNodeFeatureLabels_AcceleratableFalseGuard(t *testing.T) {
	nvidiaGrp := device.DevicesGroup{
		ID:           "h100",
		Manufacturer: nodefeature.ManufacturerNVIDIA,
		Name:         "NVIDIA H100",
		Memory:       81920,
		Accelerators: []device.Accelerator{{ID: "gpu-0"}},
	}

	testCases := []struct {
		name        string
		ownGroups   device.DevicesGroupList
		nodeGroups  device.DevicesGroupList
		allowEmpty  bool
		wantVal     string
		wantPresent bool
	}{
		{
			name:        "empty own and empty node groups with readable Devices emits acceleratable=false",
			ownGroups:   nil,
			nodeGroups:  nil,
			allowEmpty:  true,
			wantVal:     "false",
			wantPresent: true,
		},
		{
			name:        "empty own and empty node groups with transient Devices read failure withholds acceleratable=false",
			ownGroups:   nil,
			nodeGroups:  nil,
			allowEmpty:  false,
			wantPresent: false,
		},
		{
			name:        "empty own with other manufacturer in node groups withholds acceleratable=false",
			ownGroups:   nil,
			nodeGroups:  device.DevicesGroupList{nvidiaGrp},
			allowEmpty:  true,
			wantPresent: false,
		},
		{
			name:        "non-empty own groups emits acceleratable=true",
			ownGroups:   device.DevicesGroupList{nvidiaGrp},
			nodeGroups:  device.DevicesGroupList{nvidiaGrp},
			allowEmpty:  false,
			wantVal:     "true",
			wantPresent: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			labels := nodeFeatureLabels(tc.ownGroups, tc.nodeGroups, nil, nil, false, false, tc.allowEmpty)
			got, ok := labels[nodefeature.NodeAcceleratableLabelKey]
			assert.Equal(t, tc.wantPresent, ok)
			if tc.wantPresent {
				assert.Equal(t, tc.wantVal, got)
			}
		})
	}

	assert.True(t, nodeWideEmptyAllowed(nil))
	assert.True(t, nodeWideEmptyAllowed(kerrors.NewNotFound(schema.GroupResource{Resource: "devices"}, "node-1")))
	assert.False(t, nodeWideEmptyAllowed(errors.New("apiserver timeout")))
}

func TestNodeFeatureAlignment_MonotonicAcceleratableGuard(t *testing.T) {
	testCases := []struct {
		name       string
		stored     map[string]string
		reported   map[string]string
		wantSkip   bool
		wantStored map[string]string
	}{
		{
			name: "false never overwrites true",
			stored: map[string]string{
				nodefeature.NodeAcceleratableLabelKey: "true",
			},
			reported: map[string]string{
				nodefeature.NodeAcceleratableLabelKey: "false",
			},
			wantSkip: true,
			wantStored: map[string]string{
				nodefeature.NodeAcceleratableLabelKey: "true",
			},
		},
		{
			name: "false is withheld when any acceleratable manufacturer label exists",
			stored: map[string]string{
				nodefeature.AcceleratableFeatureLabelPrefix + "nvidia": "true",
			},
			reported: map[string]string{
				nodefeature.NodeAcceleratableLabelKey: "false",
			},
			wantSkip: true,
			wantStored: map[string]string{
				nodefeature.AcceleratableFeatureLabelPrefix + "nvidia": "true",
			},
		},
		{
			name: "false is withheld when any acceleratable product label exists",
			stored: map[string]string{
				nodefeature.AcceleratableFeatureLabelPrefix + "amd-mi300x": "true",
			},
			reported: map[string]string{
				nodefeature.NodeAcceleratableLabelKey: "false",
			},
			wantSkip: true,
			wantStored: map[string]string{
				nodefeature.AcceleratableFeatureLabelPrefix + "amd-mi300x": "true",
			},
		},
		{
			name: "true upgrades previously written false",
			stored: map[string]string{
				nodefeature.NodeAcceleratableLabelKey: "false",
			},
			reported: map[string]string{
				nodefeature.NodeAcceleratableLabelKey:                  "true",
				nodefeature.AcceleratableFeatureLabelPrefix + "nvidia": "true",
			},
			wantSkip: false,
			wantStored: map[string]string{
				nodefeature.NodeAcceleratableLabelKey:                  "true",
				nodefeature.AcceleratableFeatureLabelPrefix + "nvidia": "true",
			},
		},
		{
			name:   "empty NodeFeature accepts false",
			stored: map[string]string{},
			reported: map[string]string{
				nodefeature.NodeAcceleratableLabelKey: "false",
			},
			wantSkip: false,
			wantStored: map[string]string{
				nodefeature.NodeAcceleratableLabelKey: "false",
			},
		},
		{
			name: "existing false stays unchanged without API write",
			stored: map[string]string{
				nodefeature.NodeAcceleratableLabelKey: "false",
			},
			reported: map[string]string{
				nodefeature.NodeAcceleratableLabelKey: "false",
			},
			wantSkip: true,
			wantStored: map[string]string{
				nodefeature.NodeAcceleratableLabelKey: "false",
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			stored, node := nodeFeatureFixture(tc.stored)
			alignment := nodeFeatureAlignment{
				expected: &nfd.NodeFeature{Spec: nfd.NodeFeatureSpec{Labels: tc.reported}},
				node:     node,
			}

			got, skip, err := alignment.apply(stored)
			require.NoError(t, err)
			assert.Equal(t, tc.wantSkip, skip)
			assert.Equal(t, tc.wantStored, got.Spec.Labels)
		})
	}
}

func TestReportDevices_MixedVendorAndIGPUOnly(t *testing.T) {
	const nodeName = "node-intel-igpu-mixed"
	nfName := nodeName + "-gpustack-device-manager"
	node := &core.Node{
		ObjectMeta: meta.ObjectMeta{
			Name: nodeName,
			UID:  types.UID("uid-" + nodeName),
			Labels: map[string]string{
				core.LabelOSStable:   "linux",
				core.LabelArchStable: "amd64",
			},
		},
	}
	nvidiaGroups := device.DevicesGroupList{{
		ID:           "h100",
		Manufacturer: nodefeature.ManufacturerNVIDIA,
		Name:         "NVIDIA H100",
		Memory:       81920,
		Accelerators: []device.Accelerator{{ID: "gpu-0", Index: 0}},
	}}

	t.Run("iGPU-only node writes acceleratable=false", func(t *testing.T) {
		t.Setenv("KUBERNETES_NODE_NAME", nodeName)
		cli := configureFakeLoopbackClient(t, node)
		intelDet := &Detector{
			manufacturers:           sets.New(nodefeature.ManufacturerIntel),
			reportedInterfacesKnown: true,
		}
		require.NoError(t, intelDet.reportDevices(context.Background(), nil))

		nf, err := cli.NfdV1alpha1().NodeFeatures(kuberess.SystemNamespaceName).Get(
			context.Background(), nfName, meta.GetOptions{},
		)
		require.NoError(t, err)
		assert.Equal(t, "false", nf.Spec.Labels[nodefeature.NodeAcceleratableLabelKey])
	})

	t.Run("mixed-vendor node preserves nvidia acceleratable=true after intel empty pass", func(t *testing.T) {
		t.Setenv("KUBERNETES_NODE_NAME", nodeName)
		cli := configureFakeLoopbackClient(t, node)

		nvidiaDet := &Detector{
			manufacturers:           sets.New(nodefeature.ManufacturerNVIDIA),
			reportedInterfacesKnown: true,
		}
		require.NoError(t, nvidiaDet.reportDevices(context.Background(), nvidiaGroups))

		intelDet := &Detector{
			manufacturers:           sets.New(nodefeature.ManufacturerIntel),
			reportedInterfacesKnown: true,
		}
		require.NoError(t, intelDet.reportDevices(context.Background(), nil))

		nf, err := cli.NfdV1alpha1().NodeFeatures(kuberess.SystemNamespaceName).Get(
			context.Background(), nfName, meta.GetOptions{},
		)
		require.NoError(t, err)
		assert.Equal(t, "true", nf.Spec.Labels[nodefeature.NodeAcceleratableLabelKey])
		assert.Equal(t, "true", nf.Spec.Labels[nodefeature.AcceleratableFeatureLabelPrefix+"nvidia"])

		devs, err := cli.WorkerV1alpha1().Devices().Get(context.Background(), nodeName, meta.GetOptions{})
		require.NoError(t, err)
		require.Len(t, devs.Spec.Groups, 1)
		assert.Equal(t, nodefeature.ManufacturerNVIDIA, devs.Spec.Groups[0].Manufacturer)
	})

	t.Run("mixed-vendor race before nvidia writes Devices still preserves acceleratable=true", func(t *testing.T) {
		t.Setenv("KUBERNETES_NODE_NAME", nodeName)
		cli := configureFakeLoopbackClient(t, node)

		// Simulate NVIDIA having written NodeFeature before Devices exists.
		existingNF := &nfd.NodeFeature{
			ObjectMeta: meta.ObjectMeta{
				Name:      nfName,
				Namespace: kuberess.SystemNamespaceName,
			},
			Spec: nfd.NodeFeatureSpec{
				Labels: map[string]string{
					nodefeature.NodeAcceleratableLabelKey:                  "true",
					nodefeature.AcceleratableFeatureLabelPrefix + "nvidia": "true",
				},
			},
		}
		_, err := cli.NfdV1alpha1().NodeFeatures(kuberess.SystemNamespaceName).Create(
			context.Background(), existingNF, meta.CreateOptions{},
		)
		require.NoError(t, err)

		intelDet := &Detector{
			manufacturers:           sets.New(nodefeature.ManufacturerIntel),
			reportedInterfacesKnown: true,
		}
		require.NoError(t, intelDet.reportDevices(context.Background(), nil))

		nf, err := cli.NfdV1alpha1().NodeFeatures(kuberess.SystemNamespaceName).Get(
			context.Background(), nfName, meta.GetOptions{},
		)
		require.NoError(t, err)
		assert.Equal(t, "true", nf.Spec.Labels[nodefeature.NodeAcceleratableLabelKey])
	})

	t.Run("mixed-vendor reverse order upgrades intel false to nvidia true", func(t *testing.T) {
		t.Setenv("KUBERNETES_NODE_NAME", nodeName)
		cli := configureFakeLoopbackClient(t, node)

		intelDet := &Detector{
			manufacturers:           sets.New(nodefeature.ManufacturerIntel),
			reportedInterfacesKnown: true,
		}
		require.NoError(t, intelDet.reportDevices(context.Background(), nil))

		nvidiaDet := &Detector{
			manufacturers:           sets.New(nodefeature.ManufacturerNVIDIA),
			reportedInterfacesKnown: true,
		}
		require.NoError(t, nvidiaDet.reportDevices(context.Background(), nvidiaGroups))

		nf, err := cli.NfdV1alpha1().NodeFeatures(kuberess.SystemNamespaceName).Get(
			context.Background(), nfName, meta.GetOptions{},
		)
		require.NoError(t, err)
		assert.Equal(t, "true", nf.Spec.Labels[nodefeature.NodeAcceleratableLabelKey])
		assert.Equal(t, "true", nf.Spec.Labels[nodefeature.AcceleratableFeatureLabelPrefix+"nvidia"])
	})
}

func TestGetAllowedManufacturers_IncludesIntelOnLinux(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux-only detector registry check")
	}
	known := sets.New(nodefeature.GetKnownAcceleratableManufacturers()...)
	allowed := getAllowedManufacturers(known)
	assert.True(t, allowed.Has(nodefeature.ManufacturerIntel), "intel detector must be registered on linux")
	assert.Equal(t, known, allowed, "all known acceleratable manufacturers must have linux detectors")
}

type metricsStubDetector struct {
	name    string
	detect  device.DevicesGroupList
	monitor device.MetricsGroupList
}

func (s *metricsStubDetector) Name() string {
	return s.name
}

func (s *metricsStubDetector) DetectAccelerator(bool) (device.DevicesGroupList, error) {
	return s.detect, nil
}

func (s *metricsStubDetector) MonitorAccelerator(bool) (device.MetricsGroupList, error) {
	out := make(device.MetricsGroupList, len(s.monitor))
	for i := range s.monitor {
		out[i] = s.monitor[i]
		out[i].Accelerators = append([]device.AcceleratorMetrics(nil), s.monitor[i].Accelerators...)
	}
	return out, nil
}

type closingDetector struct {
	*scriptedDetector
	closeErr   error
	closeCalls atomic.Int64
}

func (c *closingDetector) Close() error {
	c.closeCalls.Add(1)
	return c.closeErr
}

func TestMonitorAcceleratorEnrichesMetadata(t *testing.T) {
	coresUtil := uint32(64)
	migParts := []device.AcceleratorPartitionMetrics{
		{
			ID:                "MIG-0",
			GPUInstanceID:     1,
			Memory:            10240,
			MemoryUsage:       2048,
			MemoryUtilization: 20,
			CoresUtilization:  &coresUtil,
		},
	}

	cases := []struct {
		name      string
		runDetect bool
		detectors []device.Detector
		want      device.MetricsGroupList
	}{
		{
			name:      "enriches index and model across multiple vendors and groups while preserving vendor fields",
			runDetect: true,
			detectors: []device.Detector{
				&metricsStubDetector{
					name: "nvidia",
					detect: device.DevicesGroupList{
						{
							ID:           "h100",
							Manufacturer: "nvidia",
							Name:         "NVIDIA H100 80GB HBM3",
							Accelerators: []device.Accelerator{
								{ID: "gpu-0", Index: 0},
								{ID: "gpu-1", Index: 1},
							},
						},
						{
							ID:           "l40s",
							Manufacturer: "nvidia",
							Name:         "NVIDIA L40S",
							Accelerators: []device.Accelerator{
								{ID: "gpu-2", Index: 2},
							},
						},
					},
					monitor: device.MetricsGroupList{
						{
							Manufacturer: "nvidia",
							Accelerators: []device.AcceleratorMetrics{
								{
									ID:         "gpu-0",
									MigEnabled: true,
									Partitions: migParts,
								},
								{
									ID:    "gpu-1",
									Model: "Custom Vendor Model",
								},
								{
									ID:               "gpu-2",
									CoresUtilization: 55,
								},
								{
									ID: "gpu-unknown",
								},
							},
						},
					},
				},
				&metricsStubDetector{
					name: "amd",
					detect: device.DevicesGroupList{
						{
							ID:           "mi300x",
							Manufacturer: "amd",
							Name:         "AMD Instinct MI300X",
							Accelerators: []device.Accelerator{
								{ID: "gpu-0", Index: 0},
								{ID: "amd-3", Index: 3},
							},
						},
					},
					monitor: device.MetricsGroupList{
						{
							Manufacturer: "amd",
							Accelerators: []device.AcceleratorMetrics{
								{ID: "gpu-0"},
								{ID: "amd-3"},
							},
						},
					},
				},
			},
			want: device.MetricsGroupList{
				{
					Manufacturer: "nvidia",
					Accelerators: []device.AcceleratorMetrics{
						{
							ID:         "gpu-0",
							Index:      0,
							Model:      "NVIDIA H100 80GB HBM3",
							MigEnabled: true,
							Partitions: migParts,
						},
						{
							ID:    "gpu-1",
							Index: 1,
							Model: "Custom Vendor Model",
						},
						{
							ID:               "gpu-2",
							Index:            2,
							Model:            "NVIDIA L40S",
							CoresUtilization: 55,
						},
						{
							ID: "gpu-unknown",
						},
					},
				},
				{
					Manufacturer: "amd",
					Accelerators: []device.AcceleratorMetrics{
						{
							ID:    "gpu-0",
							Index: 0,
							Model: "AMD Instinct MI300X",
						},
						{
							ID:    "amd-3",
							Index: 3,
							Model: "AMD Instinct MI300X",
						},
					},
				},
			},
		},
		{
			name:      "enriches mock multi-vendor groups and empty manufacturer fallback",
			runDetect: true,
			detectors: []device.Detector{
				&metricsStubDetector{
					name: "mock",
					detect: device.DevicesGroupList{
						{
							ID:           "h100",
							Manufacturer: "nvidia",
							Name:         "NVIDIA H100 80GB HBM3",
							Accelerators: []device.Accelerator{
								{ID: "mock-nv-0", Index: 0},
							},
						},
						{
							ID:           "mi300x",
							Manufacturer: "amd",
							Name:         "AMD Instinct MI300X",
							Accelerators: []device.Accelerator{
								{ID: "mock-amd-1", Index: 1},
							},
						},
						{
							ID:           "fallback",
							Manufacturer: "",
							Name:         "Mock Fallback Model",
							Accelerators: []device.Accelerator{
								{ID: "mock-fb-2", Index: 2},
							},
						},
					},
					monitor: device.MetricsGroupList{
						{
							Manufacturer: "nvidia",
							Accelerators: []device.AcceleratorMetrics{
								{ID: "mock-nv-0"},
							},
						},
						{
							Manufacturer: "amd",
							Accelerators: []device.AcceleratorMetrics{
								{ID: "mock-amd-1"},
							},
						},
						{
							Manufacturer: "",
							Accelerators: []device.AcceleratorMetrics{
								{ID: "mock-fb-2"},
							},
						},
					},
				},
			},
			want: device.MetricsGroupList{
				{
					Manufacturer: "nvidia",
					Accelerators: []device.AcceleratorMetrics{
						{
							ID:    "mock-nv-0",
							Index: 0,
							Model: "NVIDIA H100 80GB HBM3",
						},
					},
				},
				{
					Manufacturer: "amd",
					Accelerators: []device.AcceleratorMetrics{
						{
							ID:    "mock-amd-1",
							Index: 1,
							Model: "AMD Instinct MI300X",
						},
					},
				},
				{
					Manufacturer: "",
					Accelerators: []device.AcceleratorMetrics{
						{
							ID:    "mock-fb-2",
							Index: 2,
							Model: "Mock Fallback Model",
						},
					},
				},
			},
		},
		{
			name:      "monitor before detect leaves metrics untouched",
			runDetect: false,
			detectors: []device.Detector{
				&metricsStubDetector{
					name: "nvidia",
					monitor: device.MetricsGroupList{
						{
							Manufacturer: "nvidia",
							Accelerators: []device.AcceleratorMetrics{
								{
									ID:         "gpu-0",
									MigEnabled: true,
									Partitions: migParts,
								},
							},
						},
					},
				},
			},
			want: device.MetricsGroupList{
				{
					Manufacturer: "nvidia",
					Accelerators: []device.AcceleratorMetrics{
						{
							ID:         "gpu-0",
							MigEnabled: true,
							Partitions: migParts,
						},
					},
				},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := &Detector{detectors: tc.detectors}
			if tc.runDetect {
				_, unmeasured := d.DetectAccelerator(context.Background())
				require.Empty(t, unmeasured)
			}

			got, unmeasured := d.MonitorAccelerator(context.Background())
			require.Empty(t, unmeasured)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestDetectorClose(t *testing.T) {
	errFirst := errors.New("first close failed")
	errSecond := errors.New("second close failed")

	cases := []struct {
		name         string
		build        func() (*Detector, []*closingDetector)
		wantErrs     []error
		wantNoErr    bool
		wantAllCalls int64
	}{
		{
			name: "closes all io.Closer detectors and ignores non-closers",
			build: func() (*Detector, []*closingDetector) {
				c1 := &closingDetector{scriptedDetector: newScriptedDetector("nvidia", nil, nil)}
				c2 := &closingDetector{scriptedDetector: newScriptedDetector("thead", nil, nil)}
				plain := newScriptedDetector("amd", nil, nil)
				return &Detector{detectors: []device.Detector{c1, plain, c2}}, []*closingDetector{c1, c2}
			},
			wantNoErr:    true,
			wantAllCalls: 1,
		},
		{
			name: "continues closing remaining detectors when an earlier closer errors",
			build: func() (*Detector, []*closingDetector) {
				c1 := &closingDetector{scriptedDetector: newScriptedDetector("nvidia", nil, nil), closeErr: errFirst}
				plain := newScriptedDetector("amd", nil, nil)
				c2 := &closingDetector{scriptedDetector: newScriptedDetector("thead", nil, nil), closeErr: errSecond}
				c3 := &closingDetector{scriptedDetector: newScriptedDetector("iluvatar", nil, nil)}
				return &Detector{detectors: []device.Detector{c1, plain, c2, c3}}, []*closingDetector{c1, c2, c3}
			},
			wantErrs:     []error{errFirst, errSecond},
			wantAllCalls: 1,
		},
		{
			name: "no closers returns nil",
			build: func() (*Detector, []*closingDetector) {
				plain := newScriptedDetector("amd", nil, nil)
				return &Detector{detectors: []device.Detector{plain}}, nil
			},
			wantNoErr:    true,
			wantAllCalls: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, closers := tc.build()
			err := d.Close()
			if tc.wantNoErr {
				assert.NoError(t, err)
			} else {
				require.Error(t, err)
				for _, wantErr := range tc.wantErrs {
					assert.ErrorIs(t, err, wantErr)
				}
			}
			for _, c := range closers {
				assert.Equal(t, tc.wantAllCalls, c.closeCalls.Load(), "closer %s must be invoked", c.Name())
			}
		})
	}
}

func TestDetectorStartClosesDetectorsOnCancel(t *testing.T) {
	c1 := &closingDetector{
		scriptedDetector: newScriptedDetector("alpha", []scriptedPass{{groups: groupsFixture("alpha", "dev-0")}}, nil),
	}
	c2 := &closingDetector{
		scriptedDetector: newScriptedDetector("beta", []scriptedPass{{groups: groupsFixture("beta", "dev-0")}}, nil),
	}
	d := &Detector{
		manufacturers: sets.New("alpha", "beta"),
		noFastFailed:  true,
		detectors:     []device.Detector{c1, c2},
		monitorPeriod: 10 * time.Millisecond,
	}

	t.Setenv("KUBERNETES_NODE_NAME", "")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = d.Start(ctx)
	}()

	awaitPasses(t, c1.detected, 1, "detect")
	cancel()

	select {
	case <-done:
	case <-time.After(detectorTimeout):
		t.Fatal("Detector.Start did not return after context cancellation")
	}

	assert.Equal(t, int64(1), c1.closeCalls.Load(), "alpha detector must be closed on shutdown")
	assert.Equal(t, int64(1), c2.closeCalls.Load(), "beta detector must be closed on shutdown")
}

type telemetrySpyDetector struct {
	*scriptedDetector

	processCalls   atomic.Int64
	partitionCalls atomic.Int64
	topologyCalls  atomic.Int64
	affinityCalls  atomic.Int64
}

func (s *telemetrySpyDetector) MonitorAcceleratorProcesses(
	_ bool, _ sets.Set[string],
) (device.AcceleratorProcessesGroup, error) {
	s.processCalls.Add(1)
	return device.AcceleratorProcessesGroup{Manufacturer: s.name}, nil
}

func (s *telemetrySpyDetector) MonitorAcceleratorPartitions(
	_ bool, _ []device.AcceleratorPartitionRequest,
) (device.AcceleratorPartitionsGroup, error) {
	s.partitionCalls.Add(1)
	return device.AcceleratorPartitionsGroup{Manufacturer: s.name}, nil
}

func (s *telemetrySpyDetector) DetectAcceleratorTopology(_ bool) (device.DeviceTopologyMatrix, error) {
	s.topologyCalls.Add(1)
	return device.DeviceTopologyMatrix{
		Manufacturer: s.name,
		Devices:      []device.DeviceTopologyEntry{{Index: 0, UUID: "dev-0"}},
		Distances:    [][]device.TopologyDistance{{device.TopologyDistanceSelf}},
	}, nil
}

func (s *telemetrySpyDetector) DetectAcceleratorRDMAAffinities(
	_ bool, _ []device.NormalizedTopologyDevice, _ []device.RDMAPortInfo,
) ([]device.AcceleratorRDMAAffinity, error) {
	s.affinityCalls.Add(1)
	return nil, nil
}

func TestOptOutFlagsParsingAndWiring(t *testing.T) {
	cases := []struct {
		name      string
		args      []string
		wantAccel bool
		wantIface bool
		wantTopo  bool
	}{
		{
			name: "all telemetry and topology flags default to enabled",
			args: nil,
		},
		{
			name:      "no-accelerator-metrics disables only accelerator metrics",
			args:      []string{"--no-accelerator-metrics"},
			wantAccel: true,
		},
		{
			name:      "no-interface-metrics disables only interface metrics",
			args:      []string{"--no-interface-metrics"},
			wantIface: true,
		},
		{
			name:     "no-topology disables only topology",
			args:     []string{"--no-topology"},
			wantTopo: true,
		},
		{
			name:      "all three opt-out flags can be combined",
			args:      []string{"--no-accelerator-metrics", "--no-interface-metrics", "--no-topology"},
			wantAccel: true,
			wantIface: true,
			wantTopo:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts := NewOptions()
			fs := pflag.NewFlagSet("opt-out-test", pflag.ContinueOnError)
			opts.AddFlags(fs)
			require.NoError(t, fs.Parse(tc.args))
			require.NoError(t, opts.Validate(context.Background()))

			cfg, err := opts.Complete(context.Background())
			require.NoError(t, err)
			assert.Equal(t, tc.wantAccel, cfg.NoAcceleratorMetrics)
			assert.Equal(t, tc.wantIface, cfg.NoInterfaceMetrics)
			assert.Equal(t, tc.wantTopo, cfg.NoTopology)

			det, err := cfg.Apply(context.Background())
			require.NoError(t, err)
			assert.Equal(t, tc.wantAccel, det.NoAcceleratorMetrics())
			assert.Equal(t, tc.wantIface, det.NoInterfaceMetrics())
			assert.Equal(t, tc.wantTopo, det.NoTopology())
		})
	}
}

func TestDetectorStart_NoAcceleratorMetrics(t *testing.T) {
	const nodeName = "node-no-accel-metrics"
	nodeFixture := func() *core.Node {
		return &core.Node{
			ObjectMeta: meta.ObjectMeta{
				Name: nodeName,
				UID:  types.UID("uid-" + nodeName),
				Labels: map[string]string{
					core.LabelOSStable:   "linux",
					core.LabelArchStable: "amd64",
				},
			},
		}
	}

	t.Run("skips all monitor passes without round-0 detect storm when report succeeds", func(t *testing.T) {
		t.Setenv("KUBERNETES_NODE_NAME", nodeName)
		_ = configureFakeLoopbackClient(t, nodeFixture())

		spy := &telemetrySpyDetector{
			scriptedDetector: newScriptedDetector(
				"nvidia",
				[]scriptedPass{{groups: groupsFixture("nvidia", "gpu-0")}},
				nil,
			),
		}
		var rdmaReads atomic.Int64
		rdmaTick := make(chan struct{}, 64)

		d := &Detector{
			manufacturers:        sets.New("nvidia"),
			noFastFailed:         true,
			noAcceleratorMetrics: true,
			noTopology:           true,
			detectors:            []device.Detector{spy},
			monitorPeriod:        5 * time.Millisecond,
			rdmaInterfaceReader: func() ([]device.RDMADevice, error) {
				rdmaReads.Add(1)
				announce(rdmaTick)
				return []device.RDMADevice{{Name: "mlx5_0"}}, nil
			},
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = d.Start(ctx)
		}()
		t.Cleanup(func() { cancel(); <-done })

		awaitPasses(t, spy.detected, 1, "detect")
		// Wait for several inner monitor ticks (1 outer + 4 inner RDMA reads).
		awaitPasses(t, rdmaTick, 5, "rdma monitor")
		cancel()
		<-done

		assert.Equal(t, int64(1), spy.detectCalls.Load(),
			"healthy node under --no-accelerator-metrics must not storm DetectAccelerator on round 0")
		assert.Zero(t, spy.monitorCalls.Load(), "MonitorAccelerator must not be called")
		assert.Zero(t, spy.processCalls.Load(), "MonitorAcceleratorProcesses must not be called")
		assert.Zero(t, spy.partitionCalls.Load(), "MonitorAcceleratorPartitions must not be called")
		assert.Nil(t, d.MonitorSnapshot(), "MonitorSnapshot must remain nil")
	})

	t.Run("retries immediately when reportDevices fails", func(t *testing.T) {
		// Unset KUBERNETES_NODE_NAME so reportDevices fails cleanly on every pass.
		t.Setenv("KUBERNETES_NODE_NAME", "")

		spy := &telemetrySpyDetector{
			scriptedDetector: newScriptedDetector(
				"nvidia",
				[]scriptedPass{{groups: groupsFixture("nvidia", "gpu-0")}},
				nil,
			),
		}

		d := &Detector{
			manufacturers:        sets.New("nvidia"),
			noFastFailed:         true,
			noAcceleratorMetrics: true,
			noTopology:           true,
			detectors:            []device.Detector{spy},
			monitorPeriod:        5 * time.Millisecond,
			rdmaInterfaceReader: func() ([]device.RDMADevice, error) {
				return []device.RDMADevice{{Name: "mlx5_0"}}, nil
			},
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = d.Start(ctx)
		}()
		t.Cleanup(func() { cancel(); <-done })

		awaitPasses(t, spy.detected, 3, "reportFailed retry detect")
		cancel()
		<-done

		assert.GreaterOrEqual(t, spy.detectCalls.Load(), int64(3))
		assert.Zero(t, spy.monitorCalls.Load())
		assert.Zero(t, spy.processCalls.Load())
		assert.Zero(t, spy.partitionCalls.Load())
	})

	t.Run("RDMA change still triggers re-detect under --no-accelerator-metrics", func(t *testing.T) {
		t.Setenv("KUBERNETES_NODE_NAME", nodeName)
		_ = configureFakeLoopbackClient(t, nodeFixture())

		spy := &telemetrySpyDetector{
			scriptedDetector: newScriptedDetector(
				"nvidia",
				[]scriptedPass{{groups: groupsFixture("nvidia", "gpu-0")}},
				nil,
			),
		}

		var rdmaReads atomic.Int64
		d := &Detector{
			manufacturers:        sets.New("nvidia"),
			noFastFailed:         true,
			noAcceleratorMetrics: true,
			noTopology:           true,
			detectors:            []device.Detector{spy},
			monitorPeriod:        5 * time.Millisecond,
			rdmaInterfaceReader: func() ([]device.RDMADevice, error) {
				if rdmaReads.Add(1) <= 2 {
					return []device.RDMADevice{{Name: "mlx5_0"}}, nil
				}
				return []device.RDMADevice{{Name: "mlx5_0"}, {Name: "mlx5_1"}}, nil
			},
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = d.Start(ctx)
		}()
		t.Cleanup(func() { cancel(); <-done })

		awaitPasses(t, spy.detected, 2, "rdma change re-detect")
		cancel()
		<-done

		assert.GreaterOrEqual(t, spy.detectCalls.Load(), int64(2))
		assert.Zero(t, spy.monitorCalls.Load())
	})

	t.Run("detectEveryNMonitorRounds floor still triggers re-detect under --no-accelerator-metrics", func(t *testing.T) {
		t.Setenv("KUBERNETES_NODE_NAME", nodeName)
		_ = configureFakeLoopbackClient(t, nodeFixture())

		spy := &telemetrySpyDetector{
			scriptedDetector: newScriptedDetector(
				"nvidia",
				[]scriptedPass{{groups: groupsFixture("nvidia", "gpu-0")}},
				nil,
			),
		}

		var rdmaReads atomic.Int64
		d := &Detector{
			manufacturers:        sets.New("nvidia"),
			noFastFailed:         true,
			noAcceleratorMetrics: true,
			noTopology:           true,
			detectors:            []device.Detector{spy},
			monitorPeriod:        time.Millisecond,
			rdmaInterfaceReader: func() ([]device.RDMADevice, error) {
				rdmaReads.Add(1)
				return []device.RDMADevice{{Name: "mlx5_0"}}, nil
			},
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = d.Start(ctx)
		}()
		t.Cleanup(func() { cancel(); <-done })

		awaitPasses(t, spy.detected, 2, "floor re-detect")
		cancel()
		<-done

		assert.GreaterOrEqual(t, spy.detectCalls.Load(), int64(2))
		assert.GreaterOrEqual(t, rdmaReads.Load(), int64(detectEveryNMonitorRounds+1))
		assert.Zero(t, spy.monitorCalls.Load())
	})
}

func TestDetectorStart_NoTopologySkipsVendorQueries(t *testing.T) {
	const nodeName = "node-no-topology"
	node := &core.Node{
		ObjectMeta: meta.ObjectMeta{
			Name: nodeName,
			UID:  types.UID("uid-" + nodeName),
			Labels: map[string]string{
				core.LabelOSStable:   "linux",
				core.LabelArchStable: "amd64",
			},
		},
	}
	t.Setenv("KUBERNETES_NODE_NAME", nodeName)
	_ = configureFakeLoopbackClient(t, node)

	spy := &telemetrySpyDetector{
		scriptedDetector: newScriptedDetector(
			"ascend",
			[]scriptedPass{{groups: groupsFixture("ascend", "npu-0")}},
			nil,
		),
	}
	var rdmaPortInfoCalls atomic.Int64

	d := &Detector{
		manufacturers: sets.New("ascend"),
		noFastFailed:  true,
		noTopology:    true,
		detectors:     []device.Detector{spy},
		monitorPeriod: 5 * time.Millisecond,
		rdmaInterfaceReader: func() ([]device.RDMADevice, error) {
			return nil, nil
		},
		rdmaPortInfoReader: func() ([]device.RDMAPortInfo, error) {
			rdmaPortInfoCalls.Add(1)
			return nil, nil
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = d.Start(ctx)
	}()
	t.Cleanup(func() { cancel(); <-done })

	awaitPasses(t, spy.monitored, 2, "monitor")
	cancel()
	<-done

	assert.Zero(t, spy.topologyCalls.Load(), "DetectAcceleratorTopology must not be called when --no-topology is set")
	assert.Zero(t, spy.affinityCalls.Load(), "DetectAcceleratorRDMAAffinities must not be called when --no-topology is set")
	assert.Zero(t, rdmaPortInfoCalls.Load(), "rdmaPortInfoReader must not be called when --no-topology is set")
	assert.Nil(t, d.TopologySnapshot(), "TopologySnapshot must remain nil when --no-topology is set")

	direct := d.DetectTopology(context.Background())
	require.NotNil(t, direct)
	assert.Empty(t, direct.Topologies)
	assert.Empty(t, direct.RDMAPorts)
	assert.Empty(t, direct.RDMAAffinities)
	assert.Zero(t, spy.topologyCalls.Load())
	assert.Zero(t, spy.affinityCalls.Load())
}

// TestReportDevices_RestoresAcceleratorPools covers a Devices object that is created again: it has the
// pool record from its first moment, and nothing else ever brings a record back.
func TestReportDevices_RestoresAcceleratorPools(t *testing.T) {
	const nodeName, record = "node-pools", `{"gpu-0":"pool-a"}`
	copied := map[string]string{deviceplugin.LastKnownAcceleratorPoolsAnnoKey: record}
	cases := []struct {
		name            string
		nodeAnnotations map[string]string
		// existing are the annotations of the stored object, nil for none stored.
		existing map[string]string
		want     map[string]string
	}{
		{name: "a created object starts with the copied record", nodeAnnotations: copied, want: map[string]string{deviceplugin.AcceleratorPoolsAnnoKey: record}},
		{name: "a node that never had a pool creates a plain object", nodeAnnotations: map[string]string{"zone": "a"}},
		{name: "a record removed from an existing object stays removed", nodeAnnotations: copied, existing: map[string]string{"zone": "a"}, want: map[string]string{"zone": "a"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("KUBERNETES_NODE_NAME", nodeName)
			node := &core.Node{ObjectMeta: meta.ObjectMeta{Name: nodeName, UID: "uid", Annotations: c.nodeAnnotations}}
			var existing []workercore.Devices
			if c.existing != nil {
				existing = append(existing, workercore.Devices{ObjectMeta: meta.ObjectMeta{Name: nodeName, Annotations: c.existing}})
			}
			cli := configureFakeLoopbackClient(t, node, existing...)
			d := &Detector{manufacturers: sets.New("nvidia"), reportedInterfacesKnown: true}
			require.NoError(t, d.reportDevices(context.Background(), groupsFixture("nvidia", "gpu-0")))

			stored, err := cli.WorkerV1alpha1().Devices().Get(context.Background(), nodeName, meta.GetOptions{})
			require.NoError(t, err)
			assert.Equal(t, c.want, stored.Annotations)
		})
	}
}

// TestReportDevices_UnreadableNodeCreatesNothing pins that an object is never created without knowing
// the record it should start with.
func TestReportDevices_UnreadableNodeCreatesNothing(t *testing.T) {
	const nodeName = "node-unreadable"
	t.Setenv("KUBERNETES_NODE_NAME", nodeName)
	cli := configureFakeLoopbackClient(t, &core.Node{ObjectMeta: meta.ObjectMeta{Name: nodeName, UID: "uid"}})
	cli.PrependReactor("get", "nodes", func(clienttesting.Action) (bool, k8sruntime.Object, error) {
		return true, nil, errors.New("unavailable")
	})
	d := &Detector{manufacturers: sets.New("nvidia"), reportedInterfacesKnown: true}
	require.Error(t, d.reportDevices(context.Background(), groupsFixture("nvidia", "gpu-0")))

	_, err := cli.WorkerV1alpha1().Devices().Get(context.Background(), nodeName, meta.GetOptions{})
	assert.True(t, kerrors.IsNotFound(err), "%v", err)
}

// TestStartRecreatesDeletedDevicesOnNotify verifies that NotifyDevicesDeleted wakes a healthy
// monitor loop to recreate a deleted Devices CR (preserving pools-last-known) well before the
// periodic detectEveryNMonitorRounds floor, and coalesces repeated notifications safely.
func TestStartRecreatesDeletedDevicesOnNotify(t *testing.T) {
	const (
		nodeName     = "node-recreate"
		manufacturer = "alpha"
		record       = `{"dev-0":"pool-a"}`
	)

	t.Setenv("KUBERNETES_NODE_NAME", nodeName)
	node := &core.Node{ObjectMeta: meta.ObjectMeta{
		Name:        nodeName,
		UID:         "uid-recreate",
		Annotations: map[string]string{deviceplugin.LastKnownAcceleratorPoolsAnnoKey: record},
	}}
	cli := configureFakeLoopbackClient(t, node)

	// Scripted hardware stays identical across every detect and monitor pass so only
	// NotifyDevicesDeleted (or the 40-round floor) can trigger a second detect pass.
	publishedCh := make(chan sets.Set[string], 8)
	d := &Detector{
		manufacturers: sets.New(manufacturer),
		detectors: []device.Detector{newScriptedDetector(manufacturer,
			[]scriptedPass{{groups: groupsFixture(manufacturer, "dev-0")}},
			[]scriptedPass{{groups: groupsFixture(manufacturer, "dev-0")}},
		)},
		monitorPeriod:           50 * time.Millisecond,
		detectedManufacturersCh: publishedCh,
		rdmaInterfaceReader:     func() ([]device.RDMADevice, error) { return nil, nil },
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = d.Start(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	// Wait for the initial detect pass to create Devices.
	select {
	case <-publishedCh:
	case <-time.After(detectorTimeout):
		t.Fatal("initial detect pass never ran")
	}
	require.Eventually(t, func() bool {
		_, err := cli.WorkerV1alpha1().Devices().Get(context.Background(), nodeName, meta.GetOptions{})
		return err == nil
	}, detectorTimeout, 10*time.Millisecond)

	// Delete Devices and burst-notify; repeated calls must coalesce and never block.
	require.NoError(t, cli.WorkerV1alpha1().Devices().Delete(context.Background(), nodeName, meta.DeleteOptions{}))
	for range 5 {
		d.NotifyDevicesDeleted()
	}

	// Recreation must happen within a few monitor periods (well under 40 * 50ms = 2s).
	require.Eventually(t, func() bool {
		got, err := cli.WorkerV1alpha1().Devices().Get(context.Background(), nodeName, meta.GetOptions{})
		return err == nil && got.Annotations[deviceplugin.AcceleratorPoolsAnnoKey] == record
	}, 750*time.Millisecond, 10*time.Millisecond, "deleted Devices was not recreated promptly with its pool record")
}
