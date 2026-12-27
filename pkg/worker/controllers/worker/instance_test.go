package worker

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	ctrlinterceptor "sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	ctrlreconcile "sigs.k8s.io/controller-runtime/pkg/reconcile"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	kueuectrlconst "sigs.k8s.io/kueue/pkg/controller/constants"

	worker "gpustack.ai/gpustack/api/worker/v1"
	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/deviceplugin"
	"gpustack.ai/gpustack/pkg/kubeclients/kubernetes/scheme"
	"gpustack.ai/gpustack/pkg/kubemeta"
	"gpustack.ai/gpustack/pkg/kubemetrics"
	"gpustack.ai/gpustack/pkg/nodefeature"
	"gpustack.ai/gpustack/pkg/setting/settingtest"
	"gpustack.ai/gpustack/pkg/systemmeta"
)

// qty parses a quantity for terse fixture construction.
func qty(s string) resource.Quantity { return resource.MustParse(s) }

// slicedDetail builds the observed accelerator Status.Detail a fixture InstanceType carries: the
// manufacturer (which getResourceRequirements reads for the accelerator resource names) and, when
// sliceable, a non-zero logical slice count so Status.Detail.IsLogicallySliceable() is true. The Pod-sizing
// path reads sliceability and manufacturer from Status.Detail, not the spec.
func slicedDetail(manufacturer string, sliceable bool) workercore.InstanceTypeDetail {
	d := workercore.InstanceTypeDetail{Manufacturer: manufacturer}
	if sliceable {
		d.SlicedDetail.Logical.Count = 128
	}
	return d
}

// qtyEqual compares quantities by value (Cmp) so the assertion does not depend
// on the SI format (BinarySI vs DecimalSI) of the operands.
func qtyEqual(t *testing.T, want, got resource.Quantity, name string) {
	t.Helper()
	assert.Zerof(t, want.Cmp(got), "%s: want %s, got %s", name, want.String(), got.String())
}

// assertResourceList checks that got has exactly the keys in want and that
// each value is equal by Quantity.Cmp.
func assertResourceList(t *testing.T, want, got core.ResourceList, label string) {
	t.Helper()
	keys := func(rl core.ResourceList) []core.ResourceName {
		out := make([]core.ResourceName, 0, len(rl))
		for k := range rl {
			out = append(out, k)
		}
		return out
	}

	assert.Equalf(t, len(want), len(got),
		"%s: expected %d entries (%v), got %d (%v)", label, len(want), keys(want), len(got), keys(got))
	for k, v := range want {
		gv, ok := got[k]
		if !assert.Truef(t, ok, "%s: missing key %s", label, k) {
			continue
		}
		qtyEqual(t, v, gv, label+"["+string(k)+"]")
	}
}

func TestGetResourceRequirements(t *testing.T) {
	accNVIDIA := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeExclusive)
	slicedCardNVIDIA := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeSliced)
	slicedMemPctNVIDIA := nodefeature.GetAcceleratableSlicedMemoryPercentageResourceName(nodefeature.ManufacturerNVIDIA)
	slicedCoresPctNVIDIA := nodefeature.GetAcceleratableSlicedCoresPercentageResourceName(nodefeature.ManufacturerNVIDIA)
	partCardNVIDIA := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModePartitioned)
	partProfileNVIDIA := nodefeature.GetAcceleratablePartitionedProfileResourceName(nodefeature.ManufacturerNVIDIA, "3g.40gb")

	cases := []struct {
		name string

		// Instance fixture.
		cpu, ram, storage string
		acc               *string // nil → pod did not request accelerator
		memPct, coresPct  int32   // AcceleratorSliced{Memory,Cores}Percentage; 0 → unset
		profile           string  // AcceleratorPartitionedProfile; "" → not a partition request

		// InstanceType fixture.
		acceleratable bool
		manufacturer  string
		sliceable     bool // → Status.Detail slicing (true → the accelerator can be sliced)

		// getResourceRequirements flags.
		withGeneral, withGeneralOvercommit, withAccelerator bool

		wantLimits   core.ResourceList
		wantRequests core.ResourceList
	}{
		{
			name: "general only, overcommit off — requests mirror limits",
			cpu:  "4", ram: "16Gi", storage: "32Gi",
			withGeneral: true,
			wantLimits: core.ResourceList{
				core.ResourceCPU:              qty("4"),
				core.ResourceMemory:           qty("16Gi"),
				core.ResourceEphemeralStorage: qty("32Gi"),
			},
			wantRequests: core.ResourceList{
				core.ResourceCPU:              qty("4"),
				core.ResourceMemory:           qty("16Gi"),
				core.ResourceEphemeralStorage: qty("32Gi"),
			},
		},
		{
			name: "general only, overcommit on, non-acceleratable — 800m / 128Mi bases",
			cpu:  "4", ram: "16Gi", storage: "32Gi",
			withGeneral: true, withGeneralOvercommit: true,
			wantLimits: core.ResourceList{
				core.ResourceCPU:              qty("4"),
				core.ResourceMemory:           qty("16Gi"),
				core.ResourceEphemeralStorage: qty("32Gi"),
			},
			wantRequests: core.ResourceList{
				core.ResourceCPU:              qty("3200m"), // 800m × 4
				core.ResourceMemory:           qty("2Gi"),   // 128Mi × 16
				core.ResourceEphemeralStorage: qty("4Gi"),   // 128Mi × 32
			},
		},
		{
			// A CPU limit below the 800m base must not produce a request above
			// the limit — the API server would reject such a Pod outright.
			name: "general only, overcommit on, non-acceleratable — sub-base CPU clamps to limit",
			cpu:  "100m", ram: "16Gi", storage: "32Gi",
			withGeneral: true, withGeneralOvercommit: true,
			wantLimits: core.ResourceList{
				core.ResourceCPU:              qty("100m"),
				core.ResourceMemory:           qty("16Gi"),
				core.ResourceEphemeralStorage: qty("32Gi"),
			},
			wantRequests: core.ResourceList{
				core.ResourceCPU:              qty("100m"), // clamped: 800m × 1 would exceed the limit
				core.ResourceMemory:           qty("2Gi"),
				core.ResourceEphemeralStorage: qty("4Gi"),
			},
		},
		{
			// The fractional core part of the limit rounds up via Value(); the
			// rounded request must still be clamped at the limit.
			name: "general only, overcommit on, non-acceleratable — fractional CPU clamps to limit",
			cpu:  "1500m", ram: "16Gi", storage: "32Gi",
			withGeneral: true, withGeneralOvercommit: true,
			wantLimits: core.ResourceList{
				core.ResourceCPU:              qty("1500m"),
				core.ResourceMemory:           qty("16Gi"),
				core.ResourceEphemeralStorage: qty("32Gi"),
			},
			wantRequests: core.ResourceList{
				core.ResourceCPU:              qty("1500m"), // clamped: 800m × 2 would exceed the limit
				core.ResourceMemory:           qty("2Gi"),
				core.ResourceEphemeralStorage: qty("4Gi"),
			},
		},
		{
			name: "general only, overcommit on, acceleratable — CPU uses 100m base",
			cpu:  "16", ram: "64Gi", storage: "128Gi", acc: ptr.To("2"),
			acceleratable: true, manufacturer: nodefeature.ManufacturerNVIDIA,
			withGeneral: true, withGeneralOvercommit: true,
			wantLimits: core.ResourceList{
				core.ResourceCPU:              qty("16"),
				core.ResourceMemory:           qty("64Gi"),
				core.ResourceEphemeralStorage: qty("128Gi"),
			},
			wantRequests: core.ResourceList{
				core.ResourceCPU:              qty("1600m"), // 100m × 16
				core.ResourceMemory:           qty("8Gi"),   // 128Mi × 64
				core.ResourceEphemeralStorage: qty("16Gi"),  // 128Mi × 128
			},
		},
		{
			name: "accelerator only — exclusive, Limits == Requests",
			cpu:  "4", ram: "16Gi", storage: "32Gi", acc: ptr.To("2"),
			acceleratable: true, manufacturer: nodefeature.ManufacturerNVIDIA,
			withAccelerator: true,
			wantLimits:      core.ResourceList{accNVIDIA: qty("2")},
			wantRequests:    core.ResourceList{accNVIDIA: qty("2")},
		},
		{
			// memory 20% / cores 20% on a sliced type → emit the card count plus the
			// per-card percentages; the Pod webhook later folds memory-% into .sliced.units.
			name: "sliced accelerator — one card, 20% memory / 20% cores",
			cpu:  "4", ram: "16Gi", storage: "32Gi", acc: ptr.To("1"), memPct: 20, coresPct: 20,
			acceleratable: true, manufacturer: nodefeature.ManufacturerNVIDIA, sliceable: true,
			withAccelerator: true,
			wantLimits: core.ResourceList{
				slicedCardNVIDIA:     qty("1"),
				slicedMemPctNVIDIA:   qty("20"),
				slicedCoresPctNVIDIA: qty("20"),
			},
			wantRequests: core.ResourceList{
				slicedCardNVIDIA:     qty("1"),
				slicedMemPctNVIDIA:   qty("20"),
				slicedCoresPctNVIDIA: qty("20"),
			},
		},
		{
			// A larger compute share than memory share is allowed.
			name: "sliced accelerator — two cards, 20% memory / 30% cores",
			cpu:  "4", ram: "16Gi", storage: "32Gi", acc: ptr.To("2"), memPct: 20, coresPct: 30,
			acceleratable: true, manufacturer: nodefeature.ManufacturerNVIDIA, sliceable: true,
			withAccelerator: true,
			wantLimits: core.ResourceList{
				slicedCardNVIDIA:     qty("2"),
				slicedMemPctNVIDIA:   qty("20"),
				slicedCoresPctNVIDIA: qty("30"),
			},
			wantRequests: core.ResourceList{
				slicedCardNVIDIA:     qty("2"),
				slicedMemPctNVIDIA:   qty("20"),
				slicedCoresPctNVIDIA: qty("30"),
			},
		},
		{
			// A 0% memory request on a sliced type falls through to exclusive whole cards.
			name: "sliced InstanceType but 0% request — exclusive whole card",
			cpu:  "4", ram: "16Gi", storage: "32Gi", acc: ptr.To("2"), memPct: 0, coresPct: 0,
			acceleratable: true, manufacturer: nodefeature.ManufacturerNVIDIA, sliceable: true,
			withAccelerator: true,
			wantLimits:      core.ResourceList{accNVIDIA: qty("2")},
			wantRequests:    core.ResourceList{accNVIDIA: qty("2")},
		},
		{
			// A partition request emits the two partition keys, both exactly 1. The
			// .partitioned.units credit key is folded by the Pod webhook from the profile's
			// VRAM, so the controller must not write it here.
			name: "partitioned accelerator — the two partition keys, both 1",
			cpu:  "4", ram: "16Gi", storage: "32Gi", acc: ptr.To("1"), profile: "3g.40gb",
			acceleratable: true, manufacturer: nodefeature.ManufacturerNVIDIA,
			withAccelerator: true,
			wantLimits: core.ResourceList{
				partCardNVIDIA:    qty("1"),
				partProfileNVIDIA: qty("1"),
			},
			wantRequests: core.ResourceList{
				partCardNVIDIA:    qty("1"),
				partProfileNVIDIA: qty("1"),
			},
		},
		{
			// A partition request wins over a logically sliceable pool's slice keys: the two
			// requests are mutually exclusive, and the webhook rejects the combination.
			name: "partitioned accelerator on a logically sliceable type — still partition keys",
			cpu:  "4", ram: "16Gi", storage: "32Gi", acc: ptr.To("1"), profile: "1g.10gb",
			acceleratable: true, manufacturer: nodefeature.ManufacturerNVIDIA, sliceable: true,
			withAccelerator: true,
			wantLimits: core.ResourceList{
				partCardNVIDIA: qty("1"),
				nodefeature.GetAcceleratablePartitionedProfileResourceName(nodefeature.ManufacturerNVIDIA, "1g.10gb"): qty("1"),
			},
			wantRequests: core.ResourceList{
				partCardNVIDIA: qty("1"),
				nodefeature.GetAcceleratablePartitionedProfileResourceName(nodefeature.ManufacturerNVIDIA, "1g.10gb"): qty("1"),
			},
		},
		{
			// A manufacturer with no partition kind yields no partition key at all, so the
			// request falls back to the whole-card shape instead of emitting an empty key.
			name: "partition profile on a manufacturer with no partition kind — whole card",
			cpu:  "4", ram: "16Gi", storage: "32Gi", acc: ptr.To("1"), profile: "3g.40gb",
			acceleratable: true, manufacturer: nodefeature.ManufacturerAscend,
			withAccelerator: true,
			wantLimits: core.ResourceList{
				nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerAscend, workercore.DeviceAllocationModeExclusive): qty("1"),
			},
			wantRequests: core.ResourceList{
				nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerAscend, workercore.DeviceAllocationModeExclusive): qty("1"),
			},
		},
		{
			name: "combined — general + accelerator",
			cpu:  "8", ram: "32Gi", storage: "64Gi", acc: ptr.To("4"),
			acceleratable: true, manufacturer: nodefeature.ManufacturerNVIDIA,
			withGeneral: true, withGeneralOvercommit: true, withAccelerator: true,
			wantLimits: core.ResourceList{
				core.ResourceCPU:              qty("8"),
				core.ResourceMemory:           qty("32Gi"),
				core.ResourceEphemeralStorage: qty("64Gi"),
				accNVIDIA:                     qty("4"),
			},
			wantRequests: core.ResourceList{
				core.ResourceCPU:              qty("800m"), // 100m × 8 (acceleratable base)
				core.ResourceMemory:           qty("4Gi"),  // 128Mi × 32
				core.ResourceEphemeralStorage: qty("8Gi"),  // 128Mi × 64
				accNVIDIA:                     qty("4"),
			},
		},
		{
			name: "accelerator requested but withAccelerator=false — no accelerator entry",
			cpu:  "4", ram: "16Gi", storage: "32Gi", acc: ptr.To("2"),
			acceleratable: true, manufacturer: nodefeature.ManufacturerNVIDIA,
			withGeneral: true,
			wantLimits: core.ResourceList{
				core.ResourceCPU:              qty("4"),
				core.ResourceMemory:           qty("16Gi"),
				core.ResourceEphemeralStorage: qty("32Gi"),
			},
			wantRequests: core.ResourceList{
				core.ResourceCPU:              qty("4"),
				core.ResourceMemory:           qty("16Gi"),
				core.ResourceEphemeralStorage: qty("32Gi"),
			},
		},
		{
			name: "acceleratable InstanceType but pod did not request accelerator (nil)",
			cpu:  "4", ram: "16Gi", storage: "32Gi", acc: nil,
			acceleratable: true, manufacturer: nodefeature.ManufacturerNVIDIA,
			withAccelerator: true,
			wantLimits:      core.ResourceList{},
			wantRequests:    core.ResourceList{},
		},
		{
			name: "acceleratable InstanceType but pod requested zero accelerator",
			cpu:  "4", ram: "16Gi", storage: "32Gi", acc: ptr.To("0"),
			acceleratable: true, manufacturer: nodefeature.ManufacturerNVIDIA,
			withAccelerator: true,
			wantLimits:      core.ResourceList{},
			wantRequests:    core.ResourceList{},
		},
		{
			name: "non-acceleratable InstanceType ignores accelerator request",
			cpu:  "4", ram: "16Gi", storage: "32Gi", acc: ptr.To("2"),
			withGeneral: true, withAccelerator: true,
			wantLimits: core.ResourceList{
				core.ResourceCPU:              qty("4"),
				core.ResourceMemory:           qty("16Gi"),
				core.ResourceEphemeralStorage: qty("32Gi"),
			},
			wantRequests: core.ResourceList{
				core.ResourceCPU:              qty("4"),
				core.ResourceMemory:           qty("16Gi"),
				core.ResourceEphemeralStorage: qty("32Gi"),
			},
		},
		{
			name: "all flags off — empty but initialized maps",
			cpu:  "4", ram: "16Gi", storage: "32Gi", acc: ptr.To("2"),
			acceleratable: true, manufacturer: nodefeature.ManufacturerNVIDIA,
			wantLimits:   core.ResourceList{},
			wantRequests: core.ResourceList{},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			inst := &workercore.Instance{}
			inst.Spec.Resources = &workercore.InstanceResources{
				CPU:          qty(c.cpu),
				RAM:          qty(c.ram),
				LocalStorage: qty(c.storage),
			}
			if c.acc != nil {
				q := qty(*c.acc)
				inst.Spec.Resources.Accelerator = &q
			}
			inst.Spec.Resources.AcceleratorSlicedMemoryPercentage = c.memPct
			inst.Spec.Resources.AcceleratorSlicedCoresPercentage = c.coresPct
			inst.Spec.Resources.AcceleratorPartitionedProfile = c.profile

			instType := &worker.InstanceType{
				Spec: workercore.InstanceTypeSpec{
					Acceleratable: c.acceleratable,
				},
				Status: workercore.InstanceTypeStatus{
					Detail: slicedDetail(c.manufacturer, c.sliceable),
				},
			}

			rr := getResourceRequirements(inst.Spec.Resources, instType,
				c.withGeneral, c.withGeneralOvercommit, c.withAccelerator)

			assert.NotNil(t, rr.Limits, "limits map should be initialized")
			assert.NotNil(t, rr.Requests, "requests map should be initialized")
			assertResourceList(t, c.wantLimits, rr.Limits, "limits")
			assertResourceList(t, c.wantRequests, rr.Requests, "requests")
		})
	}
}

func buildInstanceClient(objs ...ctrlcli.Object) ctrlcli.Client {
	return ctrlfake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithStatusSubresource(&workercore.Instance{}).
		WithObjects(objs...).
		Build()
}

func reconcileInstance(t *testing.T, cli ctrlcli.Client, namespace, name string) (ctrlreconcile.Result, error) {
	t.Helper()
	r := &InstanceReconciler{Client: cli, APIReader: cli}
	return r.Reconcile(context.Background(),
		ctrlreconcile.Request{NamespacedName: ctrlcli.ObjectKey{Namespace: namespace, Name: name}})
}

// newReadyInstance builds a running Instance (Ready, no backing Pod) referencing
// the given InstanceType.
func newReadyInstance(namespace, name, instType string) *workercore.Instance {
	return &workercore.Instance{
		ObjectMeta: meta.ObjectMeta{Namespace: namespace, Name: name},
		Spec:       workercore.InstanceSpec{Type: instType},
		Status:     workercore.InstanceStatus{Phase: InstancePhaseReady},
	}
}

func TestInstanceReconciler_Reconcile(t *testing.T) {
	cases := []struct {
		name string

		instType         string
		withInstanceType bool
		stopPolicy       kueue.StopPolicy // backing ClusterQueue StopPolicy; "" leaves it unset (None)
		withCQ           bool
		itDeleting       bool
		withPod          bool

		wantStop bool
	}{
		{
			// A Ready instance whose Pod is gone and whose InstanceType no longer
			// exists (ClusterQueue drained and deleted) must be stopped, not recreated.
			name:     "removed type stops pod-less instance",
			instType: "missing-type",
			wantStop: true,
		},
		{
			// A Hold-Inactive type (admin marked it Inactive without draining; its ClusterQueue
			// is Hold) blocks new admission but keeps running workloads, so it leaves a running
			// instance's Pod untouched.
			name:             "hold-inactive type keeps running instance",
			instType:         "hold-type",
			withInstanceType: true,
			withCQ:           true,
			stopPolicy:       kueue.Hold,
			withPod:          true,
			wantStop:         false,
		},
		{
			// A draining type (its ClusterQueue is HoldAndDrain, evicting admitted workloads)
			// stops a running instance instead of leaving the Pod behind.
			name:             "draining type stops running instance",
			instType:         "draining-type",
			withInstanceType: true,
			withCQ:           true,
			stopPolicy:       kueue.HoldAndDrain,
			withPod:          true,
			wantStop:         true,
		},
		{
			// A fully-drained HoldAndDrain queue stops even a pod-less instance: the stop keys on the
			// queue's StopPolicy, not a transient Draining phase (which a fast drain skips), so a
			// drained pool never leaves an instance able to recreate a Pod it can never schedule.
			name:             "drained holdanddrain stops pod-less instance",
			instType:         "drained-type",
			withInstanceType: true,
			withCQ:           true,
			stopPolicy:       kueue.HoldAndDrain,
			wantStop:         true,
		},
		{
			// A running instance whose type was removed is stopped, not recreated.
			name:     "removed type stops running instance",
			instType: "missing-type",
			withPod:  true,
			wantStop: true,
		},
		{
			// A running instance whose type is being deleted (has a deletion
			// timestamp, still Active) is stopped the moment teardown begins.
			name:             "deleting type stops running instance",
			instType:         "deleting-type",
			withInstanceType: true,
			withCQ:           true,
			itDeleting:       true,
			withPod:          true,
			wantStop:         true,
		},
		{
			// A healthy Active type (queue None) must not stop a running instance.
			name:             "active type keeps running instance",
			instType:         "active-type",
			withInstanceType: true,
			withCQ:           true,
			withPod:          true,
			wantStop:         false,
		},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			inst := newReadyInstance("default", "inst", c.instType)
			objs := []ctrlcli.Object{inst}
			if c.withPod {
				objs = append(objs, &core.Pod{
					ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: "inst"},
				})
			}
			if c.withInstanceType {
				it := &worker.InstanceType{
					ObjectMeta: meta.ObjectMeta{Name: c.instType},
				}
				if c.itDeleting {
					now := meta.Now()
					it.DeletionTimestamp = &now
					it.Finalizers = []string{systemmeta.LockedResourceFinalizer}
				}
				objs = append(objs, it)
			}
			if c.withCQ {
				cq := &kueue.ClusterQueue{ObjectMeta: meta.ObjectMeta{Name: c.instType}}
				if c.stopPolicy != "" {
					cq.Spec.StopPolicy = ptr.To(c.stopPolicy)
				}
				objs = append(objs, cq)
			}
			cli := buildInstanceClient(objs...)

			_, err := reconcileInstance(t, cli, "default", "inst")
			require.NoError(t, err)

			got := &workercore.Instance{}
			require.NoError(t, cli.Get(context.Background(),
				ctrlcli.ObjectKey{Namespace: "default", Name: "inst"}, got))
			assert.Equal(t, c.wantStop, got.Spec.Stop, "Spec.Stop")
		})
	}
}

// TestConvertPodFromInstance_NodePin asserts how spec.nodeName reaches the backing Pod: as a
// single kubernetes.io/hostname nodeSelector entry valued from the Node's OWN hostname label —
// which some providers set to something other than the Node object's name — and never as
// pod.spec.nodeName, which would bypass the scheduler and Kueue's admission gating. An unset pin
// renders no selector at all, so an unpinned Instance's Pod is unchanged.
func TestConvertPodFromInstance_NodePin(t *testing.T) {
	cases := []struct {
		name string

		nodeName   string
		nodeLabels map[string]string
		nodeAbsent bool

		wantSelector map[string]string
	}{
		{
			name: "unset pin renders no selector",
		},
		{
			name:         "hostname label equal to the object name",
			nodeName:     "node-1",
			nodeLabels:   map[string]string{core.LabelHostname: "node-1"},
			wantSelector: map[string]string{core.LabelHostname: "node-1"},
		},
		{
			name:         "hostname label differing from the object name",
			nodeName:     "node-1",
			nodeLabels:   map[string]string{core.LabelHostname: "node-1.internal"},
			wantSelector: map[string]string{core.LabelHostname: "node-1.internal"},
		},
		{
			name:         "node without a hostname label falls back to the object name",
			nodeName:     "node-1",
			nodeLabels:   map[string]string{},
			wantSelector: map[string]string{core.LabelHostname: "node-1"},
		},
		{
			name:         "unreadable node falls back to the object name",
			nodeName:     "node-1",
			nodeAbsent:   true,
			wantSelector: map[string]string{core.LabelHostname: "node-1"},
		},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			var objs []ctrlcli.Object
			if c.nodeName != "" && !c.nodeAbsent {
				objs = append(objs, &core.Node{
					ObjectMeta: meta.ObjectMeta{Name: c.nodeName, Labels: c.nodeLabels},
				})
			}
			cli := buildInstanceClient(objs...)
			r := &InstanceReconciler{Client: cli, APIReader: cli}

			inst := &workercore.Instance{
				ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: "inst"},
				Spec: workercore.InstanceSpec{
					Type:     "generic-type",
					NodeName: c.nodeName,
					InstanceTemplate: workercore.InstanceTemplate{
						Image: "img",
						Resources: &workercore.InstanceResources{
							CPU:          qty("1"),
							RAM:          qty("2Gi"),
							LocalStorage: qty("10Gi"),
						},
					},
					Volume: workercore.InstanceVolume{
						Ephemeral: &workercore.InstanceEphemeralVolume{Capacity: qty("10Gi")},
					},
				},
			}
			instType := &worker.InstanceType{ObjectMeta: meta.ObjectMeta{Name: "generic-type"}}

			pod := r.convertPodFromInstance(context.Background(), inst, instType, nil)

			assert.Equal(t, c.wantSelector, pod.Spec.NodeSelector, "pod node selector")
			assert.Empty(t, pod.Spec.NodeName, "pod.spec.nodeName must never be written")
		})
	}
}

// TestConvertPodFromInstance_AdditionalVolumes asserts how spec.additionalVolumes reaches the
// backing Pod: one Pod volume and one mount per entry, mounted into main alongside the workspace
// and SSH mounts, named from the entry's index so the name can never collide with the workspace,
// ssh-server, or sshd key volumes, and rendered identically on a re-render so the reconcile stays
// idempotent. An empty list leaves the Pod with only its base volumes.
func TestConvertPodFromInstance_AdditionalVolumes(t *testing.T) {
	cli := buildInstanceClient()
	r := &InstanceReconciler{Client: cli, APIReader: cli}

	newInstance := func(avs ...workercore.InstanceAdditionalVolume) *workercore.Instance {
		return &workercore.Instance{
			ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: "inst"},
			Spec: workercore.InstanceSpec{
				Type: "generic-type",
				InstanceTemplate: workercore.InstanceTemplate{
					Image:       "img",
					VolumeMount: "/workspace",
					Resources: &workercore.InstanceResources{
						CPU:          qty("1"),
						RAM:          qty("2Gi"),
						LocalStorage: qty("10Gi"),
					},
					AdditionalVolumes: avs,
				},
				SSHPublicKey: &core.LocalObjectReference{Name: "inst-ssh-key"},
				Volume: workercore.InstanceVolume{
					Ephemeral: &workercore.InstanceEphemeralVolume{Capacity: qty("10Gi")},
				},
			},
		}
	}
	instType := &worker.InstanceType{ObjectMeta: meta.ObjectMeta{Name: "generic-type"}}

	t.Run("empty list leaves the pod unchanged", func(t *testing.T) {
		pod := r.convertPodFromInstance(context.Background(), newInstance(), instType, nil)

		require.Len(t, pod.Spec.Volumes, 3, "the ssh-server emptyDir, the sshd key, and the workspace")
		assert.Equal(t, []core.VolumeMount{
			{Name: "workspace", MountPath: "/workspace"},
			{Name: "ssh-server", MountPath: "/var/run/gpustack/ssh", ReadOnly: true},
			{Name: "sshd-authorized-keys", MountPath: "/var/run/sshd-authorized-keys", ReadOnly: true},
		}, pod.Spec.Containers[0].VolumeMounts, "main mounts the workspace and read-only ssh volumes")
		// Both new fields unset must leave the Pod exactly as it renders today, and the selector is
		// the other half of that: this instance pins no node either.
		assert.Nil(t, pod.Spec.NodeSelector, "an unpinned instance adds no selector")
	})

	t.Run("every source renders one volume and one mount on main", func(t *testing.T) {
		inst := newInstance(
			workercore.InstanceAdditionalVolume{
				MountPath:  "/data",
				Persistent: &core.LocalObjectReference{Name: "dataset"},
			},
			workercore.InstanceAdditionalVolume{
				MountPath: "/etc/app",
				ReadOnly:  true,
				SubPath:   "conf",
				ConfigMap: &core.LocalObjectReference{Name: "app-config"},
			},
			workercore.InstanceAdditionalVolume{
				MountPath: "/var/run/creds",
				ReadOnly:  true,
				Secret:    &core.LocalObjectReference{Name: "app-creds"},
			},
			workercore.InstanceAdditionalVolume{
				MountPath: "/host/models",
				HostPath:  &core.HostPathVolumeSource{Path: "/mnt/models"},
			},
		)

		pod := r.convertPodFromInstance(context.Background(), inst, instType, nil)

		require.Len(t, pod.Spec.Volumes, 7, "the ssh-server emptyDir, the sshd key, the workspace and the four additions")
		added := pod.Spec.Volumes[3:]
		assert.Equal(t, "dataset", added[0].PersistentVolumeClaim.ClaimName)
		assert.Equal(t, "app-config", added[1].ConfigMap.Name)
		assert.Equal(t, "app-creds", added[2].Secret.SecretName)
		assert.Equal(t, "/mnt/models", added[3].HostPath.Path)

		for i, vol := range added {
			assert.Equal(t, additionalVolumeName(i), vol.Name, "volume name is derived from the index")
			assert.NotEqual(t, "workspace", vol.Name)
			assert.NotEqual(t, "ssh-server", vol.Name)
			assert.NotEqual(t, "sshd-authorized-keys", vol.Name)
		}

		require.Len(t, pod.Spec.Containers, 1)
		main := &pod.Spec.Containers[0]
		assert.Equal(t, []core.VolumeMount{
			{Name: "workspace", MountPath: "/workspace"},
			{Name: "additional-0", MountPath: "/data"},
			{Name: "additional-1", MountPath: "/etc/app", ReadOnly: true, SubPath: "conf"},
			{Name: "additional-2", MountPath: "/var/run/creds", ReadOnly: true},
			{Name: "additional-3", MountPath: "/host/models"},
			{Name: "ssh-server", MountPath: "/var/run/gpustack/ssh", ReadOnly: true},
			{Name: "sshd-authorized-keys", MountPath: "/var/run/sshd-authorized-keys", ReadOnly: true},
		}, main.VolumeMounts, "main carries the workspace, every addition, and read-only ssh mounts")

		again := r.convertPodFromInstance(context.Background(), inst, instType, nil)
		assert.Equal(t, pod.Spec, again.Spec, "re-rendering an unchanged instance is identical")
	})

	t.Run("an entry with no source is skipped", func(t *testing.T) {
		pod := r.convertPodFromInstance(context.Background(),
			newInstance(workercore.InstanceAdditionalVolume{MountPath: "/data"}), instType, nil)

		assert.Len(t, pod.Spec.Volumes, 3, "a sourceless entry renders no volume")
		assert.Len(t, pod.Spec.Containers[0].VolumeMounts, 3, "and no additional mount")
	})

	// The workspace is rendered by one of two branches — an emptyDir or a claim — and each appends
	// the additions itself, so a persistent workspace has to be asserted on its own.
	t.Run("a persistent workspace carries the additions too", func(t *testing.T) {
		inst := newInstance(workercore.InstanceAdditionalVolume{
			MountPath: "/etc/app",
			ConfigMap: &core.LocalObjectReference{Name: "app-config"},
		})
		inst.Spec.Volume = workercore.InstanceVolume{
			Persistent: &core.LocalObjectReference{Name: "inst-disk"},
		}

		pod := r.convertPodFromInstance(context.Background(), inst, instType, nil)

		require.Len(t, pod.Spec.Volumes, 4, "the ssh-server emptyDir, the sshd key, the claimed workspace and the addition")
		assert.Equal(t, "inst-disk", pod.Spec.Volumes[2].PersistentVolumeClaim.ClaimName,
			"the workspace is still the claim")
		assert.Equal(t, "app-config", pod.Spec.Volumes[3].ConfigMap.Name)
		assert.Equal(t, []core.VolumeMount{
			{Name: "workspace", MountPath: "/workspace"},
			{Name: "additional-0", MountPath: "/etc/app"},
			{Name: "ssh-server", MountPath: "/var/run/gpustack/ssh", ReadOnly: true},
			{Name: "sshd-authorized-keys", MountPath: "/var/run/sshd-authorized-keys", ReadOnly: true},
		}, pod.Spec.Containers[0].VolumeMounts)
	})
}

// TestConvertPodFromInstance_SlicedSSHColocatesAcceleratorOnMain asserts that an
// SSH-enabled sliced Instance runs in a single main container with the sliced
// accelerator resource on main, zero visibility requests anywhere, and a
// stage-ssh-server initContainer.
func TestConvertPodFromInstance_SlicedSSHColocatesAcceleratorOnMain(t *testing.T) {
	cli := buildInstanceClient()
	r := &InstanceReconciler{Client: cli, APIReader: cli}

	slicedCard := nodefeature.GetAcceleratableResourceName(
		nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeSliced,
	)
	visRes := nodefeature.GetAcceleratableResourceName(
		nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeVisibility,
	)

	acc := qty("1")
	inst := &workercore.Instance{
		ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: "inst"},
		Spec: workercore.InstanceSpec{
			Type: "gpu-type",
			InstanceTemplate: workercore.InstanceTemplate{
				Image: "vllm/vllm-openai:latest",
				Resources: &workercore.InstanceResources{
					CPU:                               qty("4"),
					RAM:                               qty("16Gi"),
					LocalStorage:                      qty("32Gi"),
					Accelerator:                       &acc,
					AcceleratorSlicedMemoryPercentage: 60,
					AcceleratorSlicedCoresPercentage:  100,
				},
			},
			SSHPublicKey: &core.LocalObjectReference{Name: "inst-ssh-key"},
			Volume: workercore.InstanceVolume{
				Ephemeral: &workercore.InstanceEphemeralVolume{Capacity: qty("10Gi")},
			},
		},
	}
	instType := &worker.InstanceType{
		Spec: workercore.InstanceTypeSpec{
			Acceleratable: true,
		},
		Status: workercore.InstanceTypeStatus{
			Detail: slicedDetail(nodefeature.ManufacturerNVIDIA, true),
		},
	}

	pod := r.convertPodFromInstance(context.Background(), inst, instType, nil)

	assert.Nil(t, pod.Spec.ShareProcessNamespace)
	require.Len(t, pod.Spec.InitContainers, 1, "SSH-enabled Instance stages gpustack-sshd via initContainer")
	require.Equal(t, "stage-ssh-server", pod.Spec.InitContainers[0].Name)
	require.Len(t, pod.Spec.Containers, 1, "SSH-enabled Instance renders only main")
	main := &pod.Spec.Containers[0]
	require.Equal(t, "main", main.Name)

	_, mainHas := main.Resources.Limits[slicedCard]
	assert.True(t, mainHas, "the sliced accelerator must land on main (the workload container)")
	_, mainHasVis := main.Resources.Limits[visRes]
	assert.False(t, mainHasVis, "main must not carry any visibility resource")
	_, initHasVis := pod.Spec.InitContainers[0].Resources.Limits[visRes]
	assert.False(t, initHasVis, "initContainer must not carry any visibility resource")
}

// TestConvertPodFromInstance_SSHDImageRedirectionKeepsARegistryHost asserts the sshd sidecar's
// image redirection leaves a configured registry host alone: the image settings are
// user-controlled, and a value already carrying a registry must not have its first segment
// replaced by the pull namespace -- that silently resolves to a different image. The control
// case carries no host, so the namespace replacement still happens there; without it "the guard
// holds" and "the rewrite is off" are the same green.
func TestConvertPodFromInstance_SSHDImageRedirectionKeepsARegistryHost(t *testing.T) {
	// The package's TestMain owns the loopback client (first-write-wins), so the settings Secret
	// goes through it rather than through a private fake. Left behind, the mirror namespace leaks
	// into every later image assertion in the package, so the cleanup the merge registers matters
	// here, not only the merge.
	settingtest.MergeDelegatedSettings(t, map[string]string{"container-namespace": "mirror"})

	cli := buildInstanceClient()
	r := &InstanceReconciler{Client: cli, APIReader: cli}
	acc := qty("1")
	inst := &workercore.Instance{
		ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: "inst"},
		Spec: workercore.InstanceSpec{
			Type: "gpu-type",
			InstanceTemplate: workercore.InstanceTemplate{
				Image: "vllm/vllm-openai:latest",
				Resources: &workercore.InstanceResources{
					CPU:          qty("4"),
					RAM:          qty("16Gi"),
					LocalStorage: qty("32Gi"),
					Accelerator:  &acc,
				},
			},
			SSHPublicKey: &core.LocalObjectReference{Name: "inst-ssh-key"},
			Volume: workercore.InstanceVolume{
				Ephemeral: &workercore.InstanceEphemeralVolume{Capacity: qty("10Gi")},
			},
		},
	}
	instType := &worker.InstanceType{
		Spec:   workercore.InstanceTypeSpec{Acceleratable: true},
		Status: workercore.InstanceTypeStatus{Detail: slicedDetail(nodefeature.ManufacturerNVIDIA, true)},
	}

	for _, tc := range []struct {
		name, image, want string
	}{
		{
			name:  "an image carrying a registry host is left alone",
			image: "registry.example.com/team/ssh-server:v1",
			want:  "registry.example.com/team/ssh-server:v1",
		},
		{
			name:  "an image without one gets the pull namespace",
			image: "library/ssh-server:v1",
			want:  "mirror/ssh-server:v1",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settingtest.MergeDelegatedSettings(t, map[string]string{"instance-ssh-server-image": tc.image})

			pod := r.convertPodFromInstance(context.Background(), inst, instType, nil)
			require.Len(t, pod.Spec.Containers, 1, "SSH-enabled Instance renders only main")
			require.Len(t, pod.Spec.InitContainers, 1, "SSH-enabled Instance stages gpustack-sshd via initContainer")
			assert.Equal(t, "stage-ssh-server", pod.Spec.InitContainers[0].Name)
			assert.Equal(t, tc.want, pod.Spec.InitContainers[0].Image, "stage-ssh-server image")
		})
	}
}

// TestConvertPodFromInstance_ContainerLimitsCarryTheDeclaredResources pins the denominator the
// Instance metrics surfaces divide by. Those surfaces read the totals off the backing Pod's
// container limits, which is only the Instance's declared size for as long as the Pod declares
// nothing beyond it — the sshd sidecar is built with withGeneral=false today. A sidecar that
// starts declaring general resources fails here, instead of silently inflating every utilization
// percentage the API and /metrics report.
func TestConvertPodFromInstance_ContainerLimitsCarryTheDeclaredResources(t *testing.T) {
	cases := []struct {
		name string

		withSSH bool

		wantContainers int
	}{
		{name: "workload container alone", wantContainers: 1},
		{name: "workload container with ssh initContainer", withSSH: true, wantContainers: 1},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cli := buildInstanceClient()
			r := &InstanceReconciler{Client: cli, APIReader: cli}

			inst := &workercore.Instance{
				ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: "inst"},
				Spec: workercore.InstanceSpec{
					Type: "generic-type",
					InstanceTemplate: workercore.InstanceTemplate{
						Image: "img",
						Resources: &workercore.InstanceResources{
							CPU:          qty("4"),
							RAM:          qty("16Gi"),
							LocalStorage: qty("32Gi"),
						},
					},
					Volume: workercore.InstanceVolume{
						Ephemeral: &workercore.InstanceEphemeralVolume{Capacity: qty("10Gi")},
					},
				},
			}
			if c.withSSH {
				inst.Spec.SSHPublicKey = &core.LocalObjectReference{Name: "inst-ssh-key"}
			}
			instType := &worker.InstanceType{ObjectMeta: meta.ObjectMeta{Name: "generic-type"}}

			pod := r.convertPodFromInstance(context.Background(), inst, instType, nil)
			require.Len(t, pod.Spec.Containers, c.wantContainers)

			sample := kubemetrics.NewSample(pod)
			assert.Equal(t, uint64(4000), sample.CPUTotalMilliCores, "spec.resources.cpu 4")
			assert.Equal(t, uint64(16384), sample.MemoryTotalMiB, "spec.resources.ram 16Gi")
			assert.Equal(t, uint64(32768), sample.StorageTotalMiB, "spec.resources.localStorage 32Gi")

			// The Pod-less path must total the same declared ceilings as the Pod-derived path
			// for the same spec.resources, with no Pod involved at all, and measure nothing.
			fromResources := kubemetrics.NewSampleFromResources(*inst.Spec.Resources)
			assert.Equal(t, sample.CPUTotalMilliCores, fromResources.CPUTotalMilliCores, "CPU total matches the Pod-derived total")
			assert.Equal(t, sample.MemoryTotalMiB, fromResources.MemoryTotalMiB, "memory total matches the Pod-derived total")
			assert.Equal(t, sample.StorageTotalMiB, fromResources.StorageTotalMiB, "storage total matches the Pod-derived total")
			assert.Nil(t, fromResources.CPUUsedMilliCores, "the Pod-less path measures nothing")
			assert.Nil(t, fromResources.MemoryUsedMiB, "the Pod-less path measures nothing")
			assert.Nil(t, fromResources.StorageUsedMiB, "the Pod-less path measures nothing")
		})
	}
}

// TestInstanceReconciler_AcceleratedDetailNotReadyRequeues pins the R3-High controller fail-safe:
// a running Instance whose accelerated InstanceType has no computed Status.Detail yet creates NO
// Pod and requeues, so a Pod never lands with a missing RuntimeClass or empty-manufacturer resource
// names. A later reconcile proceeds once Detail is populated.
func TestInstanceReconciler_AcceleratedDetailNotReadyRequeues(t *testing.T) {
	const typeName = "accel-type"
	inst := newReadyInstance("default", "inst", typeName)
	// Accelerated, but Status.Detail is empty — the reconciler has not computed it yet.
	it := &worker.InstanceType{
		ObjectMeta: meta.ObjectMeta{Name: typeName},
		Spec:       workercore.InstanceTypeSpec{Acceleratable: true},
	}
	cq := &kueue.ClusterQueue{ObjectMeta: meta.ObjectMeta{Name: typeName}}
	cli := buildInstanceClient(inst, it, cq)

	res, err := reconcileInstance(t, cli, "default", "inst")
	require.NoError(t, err)
	assert.Positive(t, res.RequeueAfter, "reconcile requeues while Detail is not ready")

	// No Pod was created while Detail is not ready.
	pod := &core.Pod{}
	err = cli.Get(context.Background(), ctrlcli.ObjectKey{Namespace: "default", Name: "inst"}, pod)
	assert.True(t, kerrors.IsNotFound(err), "no Pod is created while Detail is not ready")

	// A not-ready (but healthy) type does not stop the instance.
	got := &workercore.Instance{}
	require.NoError(t, cli.Get(context.Background(),
		ctrlcli.ObjectKey{Namespace: "default", Name: "inst"}, got))
	assert.False(t, got.Spec.Stop, "a not-ready type does not stop the instance")
}

// TestInstanceReconciler_NoPublishedEntranceRequeues is the entrance half of the same fail-safe, and
// it is deliberately shaped like the Detail one beside it.
//
// The queue-name label is what routes a replica into its pool, and it is read from the type's
// published status.entrance. A Pod carrying none is not queued by Kueue at all -- the kubelet runs it
// directly, charging no quota and passing none of the gates -- so no Pod may be built before the
// entrance exists.
//
// It covers a CPU-ONLY type on purpose: the Detail guard above only fires for acceleratable types, so
// a non-accelerated Instance passes straight through it and this is the only thing standing between
// it and an unqueued Pod.
//
// What makes the requeue a fail-safe and not a spin is that the entrance is published for every type,
// not only the accelerated ones: InstanceTypeReconciler.computeStatus assigns status.entrance outside
// its `if acceleratable` branch and outside the draining check, so the CPU-only type this test covers
// reaches one on the same pass an accelerated one does. Move that assignment under the accelerated
// branch and this wait becomes a loop with no exit -- which this test cannot see, because it asserts
// only that the first pass requeues.
func TestInstanceReconciler_NoPublishedEntranceRequeues(t *testing.T) {
	const typeName = "cpu-type"
	inst := newReadyInstance("default", "inst", typeName)
	// Not acceleratable, so the Detail guard does not apply; status.entrance is not published yet.
	it := &worker.InstanceType{
		ObjectMeta: meta.ObjectMeta{Name: typeName},
		Spec:       workercore.InstanceTypeSpec{Acceleratable: false},
	}
	cq := &kueue.ClusterQueue{ObjectMeta: meta.ObjectMeta{Name: typeName}}
	cli := buildInstanceClient(inst, it, cq)

	res, err := reconcileInstance(t, cli, "default", "inst")
	require.NoError(t, err)
	assert.Positive(t, res.RequeueAfter, "reconcile requeues while no entrance is published")

	pod := &core.Pod{}
	err = cli.Get(context.Background(), ctrlcli.ObjectKey{Namespace: "default", Name: "inst"}, pod)
	assert.True(t, kerrors.IsNotFound(err),
		"no Pod may be created before the type publishes the queue it belongs to")
}

// TestInstanceReconciler_EntranceRequeueTerminates asserts the half the test above cannot see:
// that the wait it pins has an end.
//
// Everything TestInstanceReconciler_NoPublishedEntranceRequeues looks at happens on the first
// reconcile, and on the first reconcile a fail-safe and a busy-wait are the same observation. What
// separates them is that InstanceTypeReconciler.computeStatus assigns status.entrance outside both
// `if acceleratable` and `if !draining`, so the CPU-only type here reaches one. Move that
// assignment under the accelerated branch and this test goes red on its second pass: no entrance is
// ever published, no Pod is ever built, and the requeue has no exit.
func TestInstanceReconciler_EntranceRequeueTerminates(t *testing.T) {
	const typeName = "cpu-type"
	ctx := context.Background()

	inst := newReadyInstance("default", "inst", typeName)
	// Sized, because this test reaches the Pod-building path the requeue guards.
	inst.Spec.InstanceTemplate = workercore.InstanceTemplate{
		Image: "img",
		Resources: &workercore.InstanceResources{
			CPU:          qty("1"),
			RAM:          qty("2Gi"),
			LocalStorage: qty("10Gi"),
		},
	}
	inst.Spec.Volume = workercore.InstanceVolume{
		Ephemeral: &workercore.InstanceEphemeralVolume{Capacity: qty("10Gi")},
	}
	it := &worker.InstanceType{
		ObjectMeta: meta.ObjectMeta{Name: typeName},
		Spec:       workercore.InstanceTypeSpec{Acceleratable: false},
	}
	cq := &kueue.ClusterQueue{ObjectMeta: meta.ObjectMeta{Name: typeName}}
	cli := buildInstanceClient(inst, it, cq)

	// Pass one: nothing is published, so no Pod and a requeue.
	res, err := reconcileInstance(t, cli, "default", "inst")
	require.NoError(t, err)
	require.Positive(t, res.RequeueAfter, "reconcile requeues while no entrance is published")

	// The type controller publishes what ends the wait. It is computed here rather than asserted
	// as a fixture constant, so the terminus this test claims is the one production produces.
	coreIT := &workercore.InstanceType{
		ObjectMeta: meta.ObjectMeta{Name: typeName},
		Spec:       workercore.InstanceTypeSpec{Acceleratable: false},
	}
	st := (&InstanceTypeReconciler{Client: cli, APIReader: cli}).computeStatus(ctx, coreIT, cq, false)
	require.NotEmpty(t, st.Entrance,
		"a CPU-only type reaches an entrance on the same pass an accelerated one does")

	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKey{Name: typeName}, it))
	it.Status = st
	require.NoError(t, cli.Update(ctx, it))

	// Pass two: the wait is over. A Pod exists, and it carries the entrance that was published.
	_, err = reconcileInstance(t, cli, "default", "inst")
	require.NoError(t, err)

	pod := &core.Pod{}
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKey{Namespace: "default", Name: "inst"}, pod),
		"the requeue ends once the type publishes an entrance")
	assert.Equal(t, st.Entrance, pod.Labels[kueuectrlconst.QueueLabel],
		"the Pod is queued at the entrance the type published")
}

// TestConvertPodFromInstance_QueueLabelIsThePublishedEntrance pins WHICH of the two spellings the
// rendered Pod carries.
//
// The published entrance and FormatLocalQueueName(type name) agree on a healthy cluster, so a
// fixture that spelled them the same could not tell a read from a recompute apart. This one spells
// them differently, which is the whole assertion.
func TestConvertPodFromInstance_QueueLabelIsThePublishedEntrance(t *testing.T) {
	const typeName = "h20-8x"
	inst := &workercore.Instance{
		ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: "inst"},
		Spec: workercore.InstanceSpec{
			Type: typeName,
			InstanceTemplate: workercore.InstanceTemplate{
				Image: "img",
				Resources: &workercore.InstanceResources{
					CPU:          qty("1"),
					RAM:          qty("2Gi"),
					LocalStorage: qty("10Gi"),
				},
			},
			Volume: workercore.InstanceVolume{
				Ephemeral: &workercore.InstanceEphemeralVolume{Capacity: qty("10Gi")},
			},
		},
	}
	it := &worker.InstanceType{
		ObjectMeta: meta.ObjectMeta{Name: typeName},
		Status:     workercore.InstanceTypeStatus{Entrance: "queue-for-h20-8x"},
	}

	cli := buildInstanceClient(inst, it)
	r := &InstanceReconciler{Client: cli, APIReader: cli}
	pod := r.convertPodFromInstance(context.Background(), inst, it, nil)

	require.NotNil(t, pod)
	assert.Equal(t, "queue-for-h20-8x", pod.Labels[kueuectrlconst.QueueLabel],
		"the label must be the entrance the type published, not one derived from its name")
	assert.NotEqual(t, nodefeature.FormatLocalQueueName(typeName),
		pod.Labels[kueuectrlconst.QueueLabel],
		"the fixture spells the two differently so this test can discriminate")
}

func TestConvertPodFromInstance_InstanceResourceTypeLabel(t *testing.T) {
	inst := &workercore.Instance{
		ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: "inst"},
		Spec: workercore.InstanceSpec{
			Type: "generic",
			InstanceTemplate: workercore.InstanceTemplate{
				Image: "img",
				Resources: &workercore.InstanceResources{
					CPU:          qty("1"),
					RAM:          qty("2Gi"),
					LocalStorage: qty("10Gi"),
				},
			},
			Volume: workercore.InstanceVolume{
				Ephemeral: &workercore.InstanceEphemeralVolume{Capacity: qty("10Gi")},
			},
		},
	}
	it := &worker.InstanceType{
		ObjectMeta: meta.ObjectMeta{Name: "generic"},
		Status:     workercore.InstanceTypeStatus{Entrance: "queue-for-generic"},
	}

	cli := buildInstanceClient(inst, it)
	r := &InstanceReconciler{Client: cli, APIReader: cli}
	pod := r.convertPodFromInstance(context.Background(), inst, it, nil)

	require.NotNil(t, pod)
	assert.Equal(t, "instances", pod.Labels[systemmeta.ResourceTypeLabel],
		"the namespace-isolation NetworkPolicy selects Instance Pods by this stable label")
}

// TestInstanceReconciler_PatchesResourceTypeLabelOnRunningPod pins the upgrade path: a Pod that
// predates the resource-type label is patched in place on the next reconcile — labels are
// metadata, so namespace isolation reaches running Pods without a restart.
func TestInstanceReconciler_PatchesResourceTypeLabelOnRunningPod(t *testing.T) {
	const (
		ns       = "default"
		name     = "inst"
		typeName = "active-type"
	)

	inst, instType, cq := newInstanceServiceFixture()
	pod := &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Namespace: ns,
			Name:      name,
			OwnerReferences: []meta.OwnerReference{{
				APIVersion: "worker.gpustack.ai/v1alpha1",
				Kind:       "Instance",
				Name:       inst.Name,
				UID:        inst.UID,
				Controller: ptr.To(true),
			}},
			Labels: map[string]string{
				deviceplugin.InstancePartOfLabelKey: string(inst.UID),
			},
		},
	}
	cli := buildInstanceClient(inst, pod, instType, cq)
	r := &InstanceReconciler{Client: cli, APIReader: cli}

	_, err := r.Reconcile(context.Background(), ctrlreconcile.Request{
		NamespacedName: ctrlcli.ObjectKey{Namespace: ns, Name: name},
	})
	require.NoError(t, err)

	updated := new(core.Pod)
	require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKey{Namespace: ns, Name: name}, updated))
	assert.Equal(t, "instances", updated.Labels[systemmeta.ResourceTypeLabel],
		"a pod that predates the label is patched in place, so the policy can select it")
}

// TestInstanceReconciler_RebuildsAdmissionRejectedPod covers the admission-rejection rebuild
// loop: a backing Pod kubelet rejected with UnexpectedAdmissionError (the device-plugin's
// Allocate failing, e.g. the cross-mode FailedPrecondition) is deleted and recreated while
// the gap between the Instance's and the Pod's creation timestamps stays within the retry
// window — the growing gap doubling as backoff and deadline, with no state persisted on the
// Instance. A Pod failed for any other reason is left alone, and a gap past the window
// leaves the failed Pod in place as the visible error.
func TestInstanceReconciler_RebuildsAdmissionRejectedPod(t *testing.T) {
	const (
		ns       = "default"
		name     = "inst"
		typeName = "active-type"
	)

	now := time.Now()
	newClient := func(instAge, podAge time.Duration, podPhase core.PodPhase, podReason string) ctrlcli.Client {
		inst := newReadyInstance(ns, name, typeName)
		inst.CreationTimestamp = meta.NewTime(now.Add(-instAge))
		pod := &core.Pod{
			ObjectMeta: meta.ObjectMeta{
				Namespace:         ns,
				Name:              name,
				CreationTimestamp: meta.NewTime(now.Add(-podAge)),
				OwnerReferences: []meta.OwnerReference{{
					APIVersion: "worker.gpustack.ai/v1alpha1",
					Kind:       "Instance",
					Name:       inst.Name,
					UID:        inst.UID,
					Controller: ptr.To(true),
				}},
			},
			Status: core.PodStatus{Phase: podPhase, Reason: podReason},
		}
		it := &worker.InstanceType{ObjectMeta: meta.ObjectMeta{Name: typeName}}
		cq := &kueue.ClusterQueue{ObjectMeta: meta.ObjectMeta{Name: typeName}}
		return buildInstanceClient(inst, pod, it, cq)
	}

	t.Run("rejected pod inside the window is deleted for a backed-off rebuild", func(t *testing.T) {
		// Instance created 1m ago, this (rebuilt) Pod 30s ago: gap 30s is within 5m.
		cli := newClient(time.Minute, 30*time.Second, core.PodFailed, _PodReasonUnexpectedAdmissionError)
		res, err := reconcileInstance(t, cli, ns, name)
		require.NoError(t, err)
		assert.Equal(t, 30*time.Second, res.RequeueAfter, "the backoff is the instance-to-pod creation gap")

		err = cli.Get(context.Background(), ctrlcli.ObjectKey{Namespace: ns, Name: name}, &core.Pod{})
		assert.True(t, kerrors.IsNotFound(err), "the rejected pod is deleted so the reconcile recreates it")

		got := &workercore.Instance{}
		require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKey{Namespace: ns, Name: name}, got))
		assert.Empty(t, got.Annotations, "the retry budget is stateless — nothing is written to the Instance")
	})

	t.Run("a fresh failure's backoff clamps to the floor", func(t *testing.T) {
		// Gap ~0 (first Pod created right after the Instance): backoff floors at 2s.
		cli := newClient(time.Second, 0, core.PodFailed, _PodReasonUnexpectedAdmissionError)
		res, err := reconcileInstance(t, cli, ns, name)
		require.NoError(t, err)
		assert.Equal(t, 2*time.Second, res.RequeueAfter)
	})

	t.Run("rejected pod past the window is left in place", func(t *testing.T) {
		// Instance created 10m ago, this Pod 1m ago: gap 9m exceeds the 5m window.
		cli := newClient(10*time.Minute, time.Minute, core.PodFailed, _PodReasonUnexpectedAdmissionError)
		_, err := reconcileInstance(t, cli, ns, name)
		require.NoError(t, err)

		pod := &core.Pod{}
		require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKey{Namespace: ns, Name: name}, pod))
		assert.Nil(t, pod.DeletionTimestamp, "past the window the failed pod stays as the visible error")
	})

	t.Run("pod failed for another reason is left alone", func(t *testing.T) {
		cli := newClient(time.Minute, 30*time.Second, core.PodFailed, "Evicted")
		_, err := reconcileInstance(t, cli, ns, name)
		require.NoError(t, err)

		pod := &core.Pod{}
		require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKey{Namespace: ns, Name: name}, pod))
		assert.Nil(t, pod.DeletionTimestamp, "a non-admission failure must not trigger a rebuild")
	})
}

func TestInstanceReconciler_ReportsAdmissionFailure(t *testing.T) {
	const (
		ns       = "default"
		name     = "inst"
		typeName = "active-type"

		admissionFailureMessage = "Pod was rejected: Allocate failed due to no healthy devices present; " +
			"cannot allocate unhealthy devices nvidia.com/gpu.sliced, which is unexpected"
	)

	cases := []struct {
		name        string
		message     string
		conditions  []core.PodCondition
		wantMessage string
	}{
		{
			name:        "reports the admission rejection message without conditions",
			message:     admissionFailureMessage,
			wantMessage: admissionFailureMessage,
		},
		{
			name:        "falls back to the admission rejection reason",
			wantMessage: _PodReasonUnexpectedAdmissionError,
		},
		{
			name:    "preserves admission failure over initialization conditions",
			message: admissionFailureMessage,
			conditions: []core.PodCondition{
				{Type: core.PodScheduled, Status: core.ConditionTrue},
				{Type: core.PodInitialized, Status: core.ConditionFalse, Reason: "ContainersNotInitialized"},
			},
			wantMessage: admissionFailureMessage,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			created := time.Unix(0, 0)
			inst := newReadyInstance(ns, name, typeName)
			inst.UID = "instance-uid"
			inst.CreationTimestamp = meta.NewTime(created)
			inst.Status.PhaseMessage = "previous phase message"
			pod := &core.Pod{
				ObjectMeta: meta.ObjectMeta{
					Namespace:         ns,
					Name:              name,
					CreationTimestamp: meta.NewTime(created.Add(6 * time.Minute)),
					OwnerReferences: []meta.OwnerReference{{
						APIVersion: "worker.gpustack.ai/v1alpha1",
						Kind:       "Instance",
						Name:       inst.Name,
						UID:        inst.UID,
						Controller: ptr.To(true),
					}},
				},
				Status: core.PodStatus{
					Phase:      core.PodFailed,
					Reason:     _PodReasonUnexpectedAdmissionError,
					Message:    c.message,
					Conditions: c.conditions,
				},
			}
			it := &worker.InstanceType{ObjectMeta: meta.ObjectMeta{Name: typeName}}
			cq := &kueue.ClusterQueue{ObjectMeta: meta.ObjectMeta{Name: typeName}}
			cli := buildInstanceClient(inst, pod, it, cq)

			_, err := reconcileInstance(t, cli, ns, name)
			require.NoError(t, err)

			key := ctrlcli.ObjectKey{Namespace: ns, Name: name}
			require.NoError(t, cli.Get(context.Background(), key, &core.Pod{}))
			got := &workercore.Instance{}
			require.NoError(t, cli.Get(context.Background(), key, got))
			assert.Equal(t, "Failed", got.Status.Phase)
			assert.Equal(t, c.wantMessage, got.Status.PhaseMessage)
		})
	}
}

// TestPartitionProfileMemoryPercent pins the boundaries of the VRAM-anchored percentage, which two
// callers now share: the Instance webhook, which defaults the values onto the object, and the
// ModelDeployment renderer, which derives them at render time.
//
// THE TRUNCATION IS PINNED RATHER THAN FIXED, and the distinction is the reason this test exists.
// The division is integer, so a profile holding 49.9% of a card sizes its host resources as 49% --
// a bounded under-size of up to one percentage point. That behavior predates this package: the
// same expression shipped in the Instance webhook, and this PR moved it into one helper so a second
// caller could not drift from it. Changing the arithmetic here would silently resize every existing
// Instance, so it is recorded as behavior and left to a change that owns that consequence.
//
// The floor and the ceiling are not decoration either: a profile smaller than 1% of a card must
// still get a positive share, and a profile the detail reports as larger than the card must not
// produce a request above the whole of it.
func TestPartitionProfileMemoryPercent(t *testing.T) {
	testCases := []struct {
		name         string
		cardMemory   string
		profileMib   int64
		profile      string
		wantPct      int64
		wantSizeable bool
		why          string
	}{
		{
			name: "not a partition request at all", cardMemory: "80Gi", profile: "",
			wantPct: 0, wantSizeable: true,
			why: "an empty profile is a whole-card request, which this helper does not size",
		},
		{
			name: "an exact half", cardMemory: "80Gi", profile: "3g.40gb", profileMib: 40 << 10,
			wantPct: 50, wantSizeable: true,
		},
		{
			name:       "a share that does not divide evenly truncates DOWN",
			cardMemory: "80Gi", profile: "odd", profileMib: 40911,
			wantPct: 49, wantSizeable: true,
			why: "40911/81920 is 49.94%, and integer division floors it to 49 rather than rounding",
		},
		{
			name:       "a share below one percent is floored to one, not to zero",
			cardMemory: "80Gi", profile: "tiny", profileMib: 100,
			wantPct: 1, wantSizeable: true,
			why: "0.12% would truncate to 0, and a replica asking for 0% of the host is unschedulable",
		},
		{
			name:       "a profile larger than its card is capped at the whole card",
			cardMemory: "40Gi", profile: "impossible", profileMib: 80 << 10,
			wantPct: 100, wantSizeable: true,
			why: "a detail that reports more per instance than per card must not size above the card",
		},
		{
			name:       "a profile the detail cannot size yet is not sizeable",
			cardMemory: "80Gi", profile: "3g.40gb", profileMib: 0,
			wantPct: 0, wantSizeable: false,
			why: "transient during detection; the caller must retry rather than fall back to a card",
		},
		{
			name:       "a card with no observed memory is not sizeable",
			cardMemory: "", profile: "3g.40gb", profileMib: 40 << 10,
			wantPct: 0, wantSizeable: false,
		},
		{
			name:       "a profile the type does not offer sizes as no partition",
			cardMemory: "80Gi", profile: "not-offered", profileMib: 40 << 10,
			wantPct: 0, wantSizeable: true,
			why: "permanent rather than transient, and each caller rejects it with its own message",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			it := &workercore.InstanceType{
				ObjectMeta: meta.ObjectMeta{Name: "h20-8x"},
				Status: workercore.InstanceTypeStatus{
					Detail: workercore.InstanceTypeDetail{
						Manufacturer: nodefeature.ManufacturerNVIDIA,
						InstanceTypeAcceleratorDetail: workercore.InstanceTypeAcceleratorDetail{
							Memory: tc.cardMemory,
						},
					},
				},
			}
			it.Status.Detail.SlicedDetail.Physical.Profiles = []workercore.AcceleratorSlicedPhysicalDetailProfile{
				{Name: "3g.40gb", MemoryMib: tc.profileMib, Count: 2},
				{Name: "odd", MemoryMib: tc.profileMib, Count: 2},
				{Name: "tiny", MemoryMib: tc.profileMib, Count: 2},
				{Name: "impossible", MemoryMib: tc.profileMib, Count: 2},
			}

			pct, sizeable := PartitionProfileMemoryPercent(it, tc.profile)
			assert.Equal(t, tc.wantSizeable, sizeable, tc.why)
			assert.Equal(t, tc.wantPct, pct, tc.why)
		})
	}
}

// TestInstanceReconciler_ExpectedWriteFailuresAreQuiet pins how a reconcile ends when the Instance
// changed or was deleted after it was read. Neither is logged as an error or returned. A conflict
// requeues: the predicate passes only generation changes, so the change behind the conflict may
// deliver no event. Any other failure is still returned and logged, and the next reconcile writes
// the status in every case.
func TestInstanceReconciler_ExpectedWriteFailuresAreQuiet(t *testing.T) {
	gr := schema.GroupResource{Group: workercore.GroupVersion.Group, Resource: "instances"}
	testCases := []struct {
		name       string
		err        error
		want       ctrlreconcile.Result
		wantErr    bool
		wantLogged int
	}{
		{
			name: "a conflicting status update requeues quietly",
			err:  kerrors.NewConflict(gr, "inst", fmt.Errorf("the object has been modified")),
			want: _requeueAfterConflict,
		},
		{
			name: "a status update on a deleted instance ends quietly",
			err:  kerrors.NewNotFound(gr, "inst"),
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
			// A stopped Instance whose Pod is already gone is one status write away from Stopped.
			inst := newReadyInstance("default", "inst", "generic")
			inst.Spec.Stop = true
			systemmeta.Lock(inst)

			var injected bool
			fail := failOnce(tc.err)
			cli := ctrlinterceptor.NewClient(buildInstanceClient(inst).(ctrlcli.WithWatch), ctrlinterceptor.Funcs{
				SubResourceUpdate: func(ctx context.Context, c ctrlcli.Client, sub string, obj ctrlcli.Object, opts ...ctrlcli.SubResourceUpdateOption) error {
					if _, ok := obj.(*workercore.Instance); ok {
						if err := fail(); err != nil {
							injected = true
							return err
						}
					}
					return c.SubResource(sub).Update(ctx, obj, opts...)
				},
			})
			r := &InstanceReconciler{Client: cli, APIReader: cli}
			req := ctrlreconcile.Request{NamespacedName: ctrlcli.ObjectKey{Namespace: "default", Name: "inst"}}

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
			got := new(workercore.Instance)
			require.NoError(t, cli.Get(context.Background(), req.NamespacedName, got))
			assert.Equal(t, InstancePhaseStopped, got.Status.Phase)
		})
	}
}

// The Service lifecycle an Instance owns: one Service, kept across a stop, aligned to an edit made
// while stopped, and deleted with the Instance or as soon as it asks for no port.

const (
	// instanceServiceType is the InstanceType the Service lifecycle fixtures hang off. It is a
	// CPU-only type so no accelerator detail has to be published before a Pod can be built.
	instanceServiceType = "cpu-type"
	// instanceServiceUID is the UID the Instance fixtures carry. The fake client assigns none, and
	// the Service selector these tests pin is exactly this value.
	instanceServiceUID = types.UID("11111111-2222-3333-4444-555555555555")
	// instanceServiceObjectUID is stamped on the retained Service once it exists, so a start that
	// replaced the Service instead of reusing it would be visible.
	instanceServiceObjectUID = types.UID("aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee")
)

// instancePort builds a TCP port fixture.
func instancePort(p int32) workercore.InstancePort {
	return workercore.InstancePort{Port: p, Protocol: core.ProtocolTCP}
}

// newInstanceServiceFixture builds the Instance under test together with the healthy, already
// published type that lets its Pod be built, so a lifecycle step is not spent on the entrance wait.
func newInstanceServiceFixture(ports ...workercore.InstancePort) (*workercore.Instance,
	*worker.InstanceType, *kueue.ClusterQueue,
) {
	inst := &workercore.Instance{
		ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: "inst", UID: instanceServiceUID},
		Spec: workercore.InstanceSpec{
			Type: instanceServiceType,
			InstanceTemplate: workercore.InstanceTemplate{
				Image: "img",
				Resources: &workercore.InstanceResources{
					CPU:          qty("1"),
					RAM:          qty("2Gi"),
					LocalStorage: qty("10Gi"),
				},
				Ports: ports,
			},
			Volume: workercore.InstanceVolume{
				Ephemeral: &workercore.InstanceEphemeralVolume{Capacity: qty("10Gi")},
			},
		},
	}
	instType := &worker.InstanceType{
		ObjectMeta: meta.ObjectMeta{Name: instanceServiceType},
		Spec:       workercore.InstanceTypeSpec{Acceleratable: false},
		Status: workercore.InstanceTypeStatus{
			Entrance: nodefeature.FormatLocalQueueName(instanceServiceType),
		},
	}
	cq := &kueue.ClusterQueue{ObjectMeta: meta.ObjectMeta{Name: instanceServiceType}}
	return inst, instType, cq
}

// newInstanceServiceFixtureService builds the Service a reconciled Instance leaves behind, carrying
// the NodePort a cluster would have allocated for it.
func newInstanceServiceFixtureService(inst *workercore.Instance,
	nodePort int32,
) *core.Service {
	svc := &core.Service{
		ObjectMeta: meta.ObjectMeta{
			Namespace: inst.Namespace,
			Name:      inst.Name,
			UID:       instanceServiceObjectUID,
		},
		Spec: core.ServiceSpec{
			Type:     core.ServiceTypeNodePort,
			Selector: map[string]string{deviceplugin.InstancePartOfLabelKey: string(inst.UID)},
			Ports: []core.ServicePort{{
				Name:       "tcp-8080",
				Port:       8080,
				Protocol:   core.ProtocolTCP,
				TargetPort: intstr.FromInt32(8080),
				NodePort:   nodePort,
			}},
		},
	}
	kubemeta.ControlOnWithoutBlock(svc, inst, workercore.SchemeGroupVersionKind("Instance"))
	return svc
}

// buildInstanceServiceClient builds a client whose Service writes behave like the API server in
// the one way the fake does not: a port left without a NodePort is allocated one, and a port that
// already holds one keeps it. Without it every port would read as zero, the controller would
// requeue waiting for an allocation, and no number could ever be seen to survive a restart.
func buildInstanceServiceClient(objs ...ctrlcli.Object) ctrlcli.Client {
	next := int32(30000)
	allocate := func(obj ctrlcli.Object) {
		svc, ok := obj.(*core.Service)
		if !ok {
			return
		}
		for i := range svc.Spec.Ports {
			if svc.Spec.Ports[i].NodePort != 0 {
				continue
			}
			next++
			svc.Spec.Ports[i].NodePort = next
		}
	}
	return ctrlinterceptor.NewClient(buildInstanceClient(objs...).(ctrlcli.WithWatch),
		ctrlinterceptor.Funcs{
			Create: func(ctx context.Context, c ctrlcli.WithWatch, obj ctrlcli.Object, opts ...ctrlcli.CreateOption) error {
				allocate(obj)
				return c.Create(ctx, obj, opts...)
			},
			Update: func(ctx context.Context, c ctrlcli.WithWatch, obj ctrlcli.Object, opts ...ctrlcli.UpdateOption) error {
				allocate(obj)
				return c.Update(ctx, obj, opts...)
			},
		})
}

// setInstancePodRunning marks the backing Pod Ready the way kubelet would, so the reconciler
// publishes the Instance phase and its node ports from it.
func setInstancePodRunning(t *testing.T, cli ctrlcli.Client) {
	t.Helper()
	ctx := context.Background()
	pod := new(core.Pod)
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKey{Namespace: "default", Name: "inst"}, pod))
	pod.Status = core.PodStatus{
		Phase:  core.PodRunning,
		PodIP:  "10.244.1.5",
		PodIPs: []core.PodIP{{IP: "10.244.1.5"}},
		Conditions: []core.PodCondition{
			{Type: core.PodScheduled, Status: core.ConditionTrue},
			{Type: core.PodInitialized, Status: core.ConditionTrue},
			{Type: core.PodReady, Status: core.ConditionTrue},
		},
	}
	require.NoError(t, cli.Status().Update(ctx, pod))
}

// serviceNodePorts reads the NodePort every Service port holds, which is the mapping the whole
// lifecycle is about.
func serviceNodePorts(svc *core.Service) map[string]int32 {
	ports := make(map[string]int32, len(svc.Spec.Ports))
	for i := range svc.Spec.Ports {
		ports[svc.Spec.Ports[i].Name] = svc.Spec.Ports[i].NodePort
	}
	return ports
}

// getInstanceService reads the Instance's Service, failing the test when it is gone.
func getInstanceService(t *testing.T, cli ctrlcli.Client) *core.Service {
	t.Helper()
	svc := new(core.Service)
	require.NoError(t, cli.Get(context.Background(),
		ctrlcli.ObjectKey{Namespace: "default", Name: "inst"}, svc),
		"the Service belongs to the Instance, so it outlives the Pod")
	return svc
}

// getInstance reads the Instance under test.
func getInstance(t *testing.T, cli ctrlcli.Client) *workercore.Instance {
	t.Helper()
	inst := new(workercore.Instance)
	require.NoError(t, cli.Get(context.Background(),
		ctrlcli.ObjectKey{Namespace: "default", Name: "inst"}, inst))
	return inst
}

// reconcileInstanceUntilSettled reconciles until a pass reports no requeue, which is how a
// lifecycle step reaches its end state: the pass that deletes or creates something reports a
// requeue, and the pass after it reports the outcome.
func reconcileInstanceUntilSettled(t *testing.T, cli ctrlcli.Client) {
	t.Helper()
	for range 5 {
		res, err := reconcileInstance(t, cli, "default", "inst")
		require.NoError(t, err)
		if res.RequeueAfter == 0 && !res.Requeue {
			return
		}
	}
	t.Fatal("reconcile did not settle within 5 passes")
}

// updateInstanceSpec applies a spec edit to the Instance under test.
func updateInstanceSpec(t *testing.T, cli ctrlcli.Client, edit func(*workercore.Instance)) {
	t.Helper()
	inst := getInstance(t, cli)
	edit(inst)
	require.NoError(t, cli.Update(context.Background(), inst))
}

// TestInstanceReconciler_ServicePreservedAcrossStopAndRestart pins the reason the Service belongs
// to the Instance: a user who stops an Instance to free its accelerator and starts it again must
// find the address they were given still waiting.
//
// The Service selects the Pod by the part-of label alone and is owned by the Instance, so deleting
// the Pod cannot collect it and a replacement Pod is selected without the Service changing. A start
// therefore has nothing to recreate, which the Service UID pins as firmly as the port number does.
func TestInstanceReconciler_ServicePreservedAcrossStopAndRestart(t *testing.T) {
	ctx := context.Background()
	inst, instType, cq := newInstanceServiceFixture(instancePort(8080))
	cli := buildInstanceServiceClient(inst, instType, cq)

	// The first pass builds the Pod and the Service; the pass that follows reports the running Pod.
	reconcileInstanceUntilSettled(t, cli)
	setInstancePodRunning(t, cli)
	reconcileInstanceUntilSettled(t, cli)

	svc := getInstanceService(t, cli)
	allocated := serviceNodePorts(svc)
	require.Equal(t, map[string]int32{"tcp-8080": 30001}, allocated,
		"the API server allocates a node port for the Instance's port")

	// The owner is the Instance, not the Pod the Service fronts. An owner reference naming the Pod
	// would let the stop below collect the Service, which is the defect this lifecycle replaced.
	owner := kubemeta.GetControllerOfNoCopy(svc)
	require.NotNil(t, owner, "the Service names a controller owner")
	assert.Equal(t, "Instance", owner.Kind, "the owner is the Instance")
	assert.Equal(t, workercore.SchemeGroupVersionKind("Instance").GroupVersion().String(),
		owner.APIVersion, "and it is named in the Instance's own API version")
	assert.Equal(t, inst.Name, owner.Name)
	assert.Equal(t, instanceServiceUID, owner.UID)
	assert.True(t, ptr.Deref(owner.Controller, false), "as the controller owner")

	// The selector is the part-of label alone. Copying the Pod's labels would bind the Service to a
	// queue name, which an edit of the Instance's type rewrites, selecting nothing afterwards.
	assert.Equal(t, map[string]string{
		deviceplugin.InstancePartOfLabelKey: string(instanceServiceUID),
	}, svc.Spec.Selector, "the Service selects its Pod by the part-of label alone")
	assert.Equal(t, core.ServiceTypeNodePort, svc.Spec.Type)

	running := getInstance(t, cli)
	require.Len(t, running.Status.Ports, 1, "a running Instance publishes the port it is reached on")
	firstNodePort := running.Status.Ports[0].NodePort

	// The API server stamps the UID it assigned, so a later start that replaced the Service would
	// leave a different one behind.
	svc.UID = instanceServiceObjectUID
	require.NoError(t, cli.Update(ctx, svc))

	// Stop. The Pod goes, the Service stays, and the Instance stops advertising an address.
	updateInstanceSpec(t, cli, func(inst *workercore.Instance) { inst.Spec.Stop = true })
	reconcileInstanceUntilSettled(t, cli)

	err := cli.Get(ctx, ctrlcli.ObjectKey{Namespace: "default", Name: "inst"}, &core.Pod{})
	assert.True(t, kerrors.IsNotFound(err), "stopping deletes the backing Pod")

	stopped := getInstanceService(t, cli)
	assert.Equal(t, allocated, serviceNodePorts(stopped),
		"stopping must not release the node port the user connects to")
	assert.Equal(t, instanceServiceObjectUID, stopped.UID, "and it must not replace the Service")

	stoppedInst := getInstance(t, cli)
	assert.Equal(t, InstancePhaseStopped, stoppedInst.Status.Phase)
	assert.Empty(t, stoppedInst.Status.Ports, "a stopped Instance serves nothing, so it reports no port")

	// Start. A Pod is built again and the retained Service selects it without changing at all.
	updateInstanceSpec(t, cli, func(inst *workercore.Instance) { inst.Spec.Stop = false })
	reconcileInstanceUntilSettled(t, cli)

	pod := new(core.Pod)
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKey{Namespace: "default", Name: "inst"}, pod),
		"starting builds a Pod again")
	for key, value := range getInstanceService(t, cli).Spec.Selector {
		assert.Equal(t, value, pod.Labels[key], "the retained Service selects the new Pod")
	}

	setInstancePodRunning(t, cli)
	reconcileInstanceUntilSettled(t, cli)

	restarted := getInstanceService(t, cli)
	assert.Equal(t, instanceServiceObjectUID, restarted.UID, "a restart reuses the Service it kept")
	assert.Equal(t, allocated, serviceNodePorts(restarted),
		"rather than publishing a new address for the user to chase")

	restartedInst := getInstance(t, cli)
	require.Len(t, restartedInst.Status.Ports, 1)
	assert.Equal(t, firstNodePort, restartedInst.Status.Ports[0].NodePort,
		"the address given before the stop is the one reported after it")
	assert.Equal(t, InstancePhaseReady, restartedInst.Status.Phase)
}

// TestInstanceReconciler_ServiceAlignedOnPortEditsWhileStopped covers spec.ports edited between a
// stop and a start, which the webhook permits in exactly that window. The retained Service is
// aligned to the edit rather than replaced, so a port that did not change keeps the number its
// user already has, and only a port the edit adds is left for the API server to allocate.
func TestInstanceReconciler_ServiceAlignedOnPortEditsWhileStopped(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name string

		// runPorts is what the Instance is started with; editedPorts is what it is stopped at.
		runPorts    []workercore.InstancePort
		editedPorts []workercore.InstancePort
		wantPorts   map[string]int32
		wantNoSvc   bool
	}{
		{
			name:        "a port added while stopped joins the Service without disturbing the other",
			runPorts:    []workercore.InstancePort{instancePort(8080)},
			editedPorts: []workercore.InstancePort{instancePort(8080), instancePort(9090)},
			wantPorts:   map[string]int32{"tcp-8080": 30001, "tcp-9090": 30002},
		},
		{
			name:        "a port removed while stopped is dropped while the other keeps its number",
			runPorts:    []workercore.InstancePort{instancePort(8080), instancePort(9090)},
			editedPorts: []workercore.InstancePort{instancePort(9090)},
			wantPorts:   map[string]int32{"tcp-9090": 30002},
		},
		{
			name:        "every port removed while stopped deletes the Service it kept",
			runPorts:    []workercore.InstancePort{instancePort(8080)},
			editedPorts: nil,
			wantNoSvc:   true,
		},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			inst, instType, cq := newInstanceServiceFixture(c.runPorts...)
			cli := buildInstanceServiceClient(inst, instType, cq)

			// Run first, so the ports that must be preserved hold numbers already.
			reconcileInstanceUntilSettled(t, cli)
			setInstancePodRunning(t, cli)
			reconcileInstanceUntilSettled(t, cli)
			runPorts := serviceNodePorts(getInstanceService(t, cli))
			require.Len(t, runPorts, len(c.runPorts), "the ports the Instance ran with are allocated")

			// Stop, edit, start. Being stopped is what makes the edit legal, and the pass that
			// follows the start is the one that has to honor it.
			updateInstanceSpec(t, cli, func(inst *workercore.Instance) { inst.Spec.Stop = true })
			reconcileInstanceUntilSettled(t, cli)
			updateInstanceSpec(t, cli, func(inst *workercore.Instance) {
				inst.Spec.Stop = false
				inst.Spec.Ports = c.editedPorts
			})
			reconcileInstanceUntilSettled(t, cli)

			// Seed a stale status.ports entry before the replacement Pod reaches Running to prove
			// status.ports is reconciled level-wise from the Service rather than only when empty.
			staleInst := getInstance(t, cli)
			staleInst.Status.Ports = []workercore.InstanceServicePort{{
				InstancePort: instancePort(1111),
				NodePort:     39999,
			}}
			require.NoError(t, cli.Status().Update(ctx, staleInst))

			setInstancePodRunning(t, cli)
			reconcileInstanceUntilSettled(t, cli)

			err := cli.Get(ctx, ctrlcli.ObjectKey{Namespace: "default", Name: "inst"}, &core.Service{})
			if c.wantNoSvc {
				assert.True(t, kerrors.IsNotFound(err),
					"an Instance that asks for no port keeps no NodePort Service")
				assert.Empty(t, getInstance(t, cli).Status.Ports,
					"a portless Instance clears any stale status.ports")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, c.wantPorts, serviceNodePorts(getInstanceService(t, cli)),
				"an unchanged port keeps its number and only an added one is allocated")

			gotStatusPorts := make(map[string]int32, len(getInstance(t, cli).Status.Ports))
			for _, sp := range getInstance(t, cli).Status.Ports {
				gotStatusPorts[getPortName(sp.InstancePort)] = sp.NodePort
			}
			assert.Equal(t, c.wantPorts, gotStatusPorts,
				"status.ports reflects the aligned Service ports once the Pod is running")
		})
	}
}

// TestInstanceReconciler_DeletingInstanceDeletesServiceAndPod pins the end of the Service's life.
// Retaining a Service is what keeps a node port across a stop, so the deletion has to clean it up
// explicitly rather than leave the allocation behind for a user who will never come back.
func TestInstanceReconciler_DeletingInstanceDeletesServiceAndPod(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name string

		// What is still standing when the deletion is first observed.
		withPod bool
		withSvc bool

		// Whether the first pass alone is enough, which it is only when nothing is left to delete.
		wantReleasedFirstPass bool
	}{
		{
			name:    "a running instance loses its Pod and its Service",
			withPod: true, withSvc: true,
		},
		{
			// A stopped instance has no Pod, so the retained Service is all that is left to clean up.
			// The pass that deletes it must not release the finalizer in the same breath: the
			// Instance would then be deleted by the API server before the Service it owns is gone.
			name:    "a stopped instance loses its retained Service before the finalizer is released",
			withSvc: true,
		},
		{
			name:                  "an instance owning nothing is released at once",
			wantReleasedFirstPass: true,
		},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			inst, instType, cq := newInstanceServiceFixture(instancePort(8080))
			// Marked as deleted and locked up front, the way a deleted Instance is observed: the
			// fake client refuses an update that sets a deletion timestamp.
			now := meta.Now()
			inst.DeletionTimestamp = &now
			systemmeta.Lock(inst)

			objs := []ctrlcli.Object{inst, instType, cq}
			if c.withPod {
				objs = append(objs, &core.Pod{ObjectMeta: meta.ObjectMeta{
					Namespace: inst.Namespace, Name: inst.Name,
					OwnerReferences: []meta.OwnerReference{{
						APIVersion: "worker.gpustack.ai/v1alpha1",
						Kind:       "Instance",
						Name:       inst.Name,
						UID:        inst.UID,
						Controller: ptr.To(true),
					}},
				}})
			}
			if c.withSvc {
				objs = append(objs, newInstanceServiceFixtureService(inst, 30001))
			}
			cli := buildInstanceServiceClient(objs...)

			// The first pass deletes what the Instance still owns.
			_, err := reconcileInstance(t, cli, "default", "inst")
			require.NoError(t, err)

			svcErr := cli.Get(ctx, ctrlcli.ObjectKey{Namespace: "default", Name: "inst"}, &core.Service{})
			podErr := cli.Get(ctx, ctrlcli.ObjectKey{Namespace: "default", Name: "inst"}, &core.Pod{})
			if c.withSvc {
				assert.True(t, kerrors.IsNotFound(svcErr), "the Service is deleted with the Instance")
			} else {
				assert.True(t, kerrors.IsNotFound(svcErr), "an Instance that owned none has none to clean up")
			}
			if c.withPod {
				assert.True(t, kerrors.IsNotFound(podErr), "the backing Pod is deleted with the Instance")
			}

			instErr := cli.Get(ctx, ctrlcli.ObjectKey{Namespace: "default", Name: "inst"},
				&workercore.Instance{})
			if !c.wantReleasedFirstPass {
				// Nothing else is left, so the Instance itself still waits: releasing the finalizer
				// while what it owns is still standing is what orphans it.
				require.NoError(t, instErr, "the Instance is not released before its Service is gone")
				got := new(workercore.Instance)
				require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKey{Namespace: "default", Name: "inst"}, got))
				assert.Contains(t, got.Finalizers, systemmeta.LockedResourceFinalizer)
			}

			// The pass that finds nothing left releases the finalizer, and the Instance goes with it.
			_, err = reconcileInstance(t, cli, "default", "inst")
			require.NoError(t, err)
			assert.True(t, kerrors.IsNotFound(
				cli.Get(ctx, ctrlcli.ObjectKey{Namespace: "default", Name: "inst"}, &workercore.Instance{}),
			),
				"the Instance is released once nothing it owns is left")
		})
	}
}

// newUnownedInstanceServiceFixtureService builds a Service that shares the Instance's namespace and
// name and belongs to nobody this controller serves. An Instance and a Service may legally collide
// on that pair, so what tells them apart is the owner reference and nothing else.
func newUnownedInstanceServiceFixtureService(inst *workercore.Instance) *core.Service {
	return &core.Service{
		ObjectMeta: meta.ObjectMeta{
			Namespace: inst.Namespace,
			Name:      inst.Name,
			Labels:    map[string]string{"app": "something-else"},
		},
		Spec: core.ServiceSpec{
			Type:     core.ServiceTypeClusterIP,
			Selector: map[string]string{"app": "something-else"},
			Ports:    []core.ServicePort{{Name: "http", Port: 80, Protocol: core.ProtocolTCP}},
		},
	}
}

// TestInstanceReconciler_RefusesAServiceItDoesNotOwn states that a name collision is reported or
// ignored, never resolved. The lookup is by namespace and name alone, so a Service belonging to
// something else is otherwise indistinguishable from this Instance's own, and taking it over would
// redirect or delete whatever already points at it -- the one failure here nobody would find in
// this operator's logs.
//
// The three cases are the three ways the Service is reached, and each ends differently on purpose:
// a ported Instance refuses and surfaces the collision, while a portless and a deleting one leave
// the stranger alone and carry on with the Instance they do own.
func TestInstanceReconciler_RefusesAServiceItDoesNotOwn(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name string

		// The Instance state that reaches the Service branch.
		ports    []workercore.InstancePort
		stopped  bool
		deleting bool

		// Whether the stranger is already going away under its own finalizer.
		terminating bool

		wantErr      bool
		wantRequeue  bool
		wantReleased bool
	}{
		{
			name:    "a ported instance reports the collision rather than redirecting the Service",
			ports:   []workercore.InstancePort{instancePort(8080)},
			wantErr: true,
		},
		{
			// The ordering this pins: a Service of someone else's that happens to be terminating
			// is still not this Instance's to wait on. Reading the deletion arm first would requeue
			// every 2s and never report the collision, so the Instance would spin in silence over
			// a name clash that needs a human.
			name:        "a terminating Service of someone else's still reports the collision",
			ports:       []workercore.InstancePort{instancePort(8080)},
			terminating: true,
			wantErr:     true,
		},
		{
			name: "a portless instance leaves it alone and carries on",
		},
		{
			name:         "a deleting instance leaves it alone and releases its finalizer",
			deleting:     true,
			wantReleased: true,
		},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			inst, instType, cq := newInstanceServiceFixture(c.ports...)
			inst.Spec.Stop = c.stopped
			if c.deleting {
				// Marked as deleted and locked up front: the fake client refuses an update that
				// sets a deletion timestamp.
				now := meta.Now()
				inst.DeletionTimestamp = &now
				systemmeta.Lock(inst)
			}
			stranger := newUnownedInstanceServiceFixtureService(inst)
			var terminatingAt meta.Time
			if c.terminating {
				// Going away under its own finalizer, which is what keeps a deleting object alive
				// here as it does in a real API server. The timestamp is cut to the second, which is
				// the precision one is stored at, so reading it back compares equal.
				now := meta.NewTime(time.Now().Truncate(time.Second))
				stranger.DeletionTimestamp = &now
				stranger.Finalizers = []string{"example.com/hold"}
				terminatingAt = now
			}
			cli := buildInstanceServiceClient(inst, instType, cq, stranger)

			res, err := reconcileInstance(t, cli, "default", "inst")
			if c.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "not owned by this instance")
			} else {
				require.NoError(t, err)
			}
			if c.wantRequeue {
				assert.Positive(t, res.RequeueAfter)
			} else {
				assert.Zero(t, res.RequeueAfter, "an ignored Service is not waited on")
			}

			// The stranger survives untouched: same selector, same type, same ports, no deletion.
			kept := new(core.Service)
			require.NoError(t, cli.Get(ctx,
				ctrlcli.ObjectKey{Namespace: "default", Name: "inst"}, kept))
			assert.Equal(t, map[string]string{"app": "something-else"}, kept.Spec.Selector)
			assert.Equal(t, core.ServiceTypeClusterIP, kept.Spec.Type)
			require.Len(t, kept.Spec.Ports, 1)
			assert.Equal(t, int32(80), kept.Spec.Ports[0].Port)
			if c.terminating {
				// It was already going when this Instance saw it, and its own deletion is the only
				// one that may be under way.
				require.NotNil(t, kept.DeletionTimestamp)
				assert.True(t, kept.DeletionTimestamp.Equal(&terminatingAt),
					"the deletion timestamp is the stranger's own and must not be changed")
			} else {
				assert.Nil(t, kept.DeletionTimestamp,
					"a Service this Instance does not own is never deleted")
			}

			if c.wantReleased {
				// The Instance is not held by a Service that was never its own.
				assert.True(t, kerrors.IsNotFound(cli.Get(ctx,
					ctrlcli.ObjectKey{Namespace: "default", Name: "inst"}, &workercore.Instance{})),
					"an unowned Service must not block the finalizer")
			}
		})
	}
}

func TestInstanceReconciler_ResolvesCanonicalPoolClusterQueueForCustomInstanceType(t *testing.T) {
	ctx := context.Background()
	canonicalCQName := "gpustack--nvidia-a10g-linux-amd64"

	instType := &worker.InstanceType{
		ObjectMeta: meta.ObjectMeta{
			Name: "a10g-custom-tier",
		},
		Spec: workercore.InstanceTypeSpec{
			GeneralGroup:     "generic",
			AcceleratorGroup: "nvidia-a10g",
			Acceleratable:    true,
			OS:               "linux",
			Arch:             "amd64",
			UnitResources:    workercore.InstanceTypeUnitResources{CPU: "4", RAM: "16Gi"},
			LocalStorage:     "100Gi",
		},
	}
	cq := &kueue.ClusterQueue{
		ObjectMeta: meta.ObjectMeta{
			Name: canonicalCQName,
		},
		Spec: kueue.ClusterQueueSpec{
			StopPolicy: ptr.To(kueue.HoldAndDrain),
		},
	}
	inst := &workercore.Instance{
		ObjectMeta: meta.ObjectMeta{
			Namespace:  "default",
			Name:       "inst-custom",
			Finalizers: []string{systemmeta.LockedResourceFinalizer},
		},
		Spec: workercore.InstanceSpec{
			Type: instType.Name,
		},
	}

	cli := buildInstanceClient(instType, (*workercore.InstanceType)(instType), cq, inst)
	r := &InstanceReconciler{Client: cli, APIReader: cli}

	reqs := r.enqueueInstancesWhenClusterQueueChanged(ctx, cq)
	require.Len(t, reqs, 1)
	assert.Equal(t, ctrlcli.ObjectKeyFromObject(inst), reqs[0].NamespacedName)

	_, err := r.Reconcile(ctx, reqs[0])
	require.NoError(t, err)

	gotInst := new(workercore.Instance)
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(inst), gotInst))
	assert.True(t, gotInst.Spec.Stop, "HoldAndDrain on the canonical pool ClusterQueue stops the Instance")
}

func TestInstance_ConvertPodFromInstance_Interface(t *testing.T) {
	rdmaShared := nodefeature.GetRDMAResourceName(workercore.DeviceAllocationModeShared)

	qtyPtr := func(s string) *resource.Quantity {
		q := qty(s)
		return &q
	}

	cases := []struct {
		name string

		acceleratable bool
		privileged    bool
		iface         *resource.Quantity

		wantRDMACount string // "" means rdma.shared must be absent
		wantMainCaps  []core.Capability
	}{
		{
			name:          "nil interface omits rdma.shared and capabilities",
			acceleratable: true,
			iface:         nil,
		},
		{
			name:          "zero interface omits rdma.shared and capabilities",
			acceleratable: true,
			iface:         qtyPtr("0"),
		},
		{
			name:          "one interface non-privileged grants rdma.shared and capabilities on main only",
			acceleratable: true,
			iface:         qtyPtr("1"),
			wantRDMACount: "1",
			wantMainCaps:  []core.Capability{"IPC_LOCK", "SYS_RESOURCE"},
		},
		{
			name:          "two interfaces non-privileged grants rdma.shared and capabilities on main only",
			acceleratable: true,
			iface:         qtyPtr("2"),
			wantRDMACount: "2",
			wantMainCaps:  []core.Capability{"IPC_LOCK", "SYS_RESOURCE"},
		},
		{
			name:          "two interfaces non-privileged on cpu-only type grants rdma.shared and capabilities",
			acceleratable: false,
			iface:         qtyPtr("2"),
			wantRDMACount: "2",
			wantMainCaps:  []core.Capability{"IPC_LOCK", "SYS_RESOURCE"},
		},
		{
			name:          "two interfaces privileged grants rdma.shared without extra capabilities",
			acceleratable: true,
			privileged:    true,
			iface:         qtyPtr("2"),
			wantRDMACount: "2",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cli := buildInstanceClient()
			r := &InstanceReconciler{Client: cli, APIReader: cli}

			inst := &workercore.Instance{
				ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: "inst", UID: types.UID("uid-1")},
				Spec: workercore.InstanceSpec{
					Type: "test-type",
					InstanceTemplate: workercore.InstanceTemplate{
						Image:      "img:latest",
						Privileged: c.privileged,
						Resources: &workercore.InstanceResources{
							CPU:          qty("4"),
							RAM:          qty("16Gi"),
							LocalStorage: qty("32Gi"),
							Interface:    c.iface,
						},
					},
					SSHPublicKey: &core.LocalObjectReference{Name: "inst-ssh-key"},
					Volume: workercore.InstanceVolume{
						Ephemeral: &workercore.InstanceEphemeralVolume{Capacity: qty("10Gi")},
					},
				},
			}
			instType := &worker.InstanceType{
				ObjectMeta: meta.ObjectMeta{Name: "test-type"},
				Spec: workercore.InstanceTypeSpec{
					Acceleratable: c.acceleratable,
				},
				Status: workercore.InstanceTypeStatus{
					Entrance: "lq-test-type",
				},
			}
			if c.acceleratable {
				inst.Spec.Resources.Accelerator = qtyPtr("1")
				instType.Status.Detail = slicedDetail(nodefeature.ManufacturerNVIDIA, false)
			}

			pod := r.convertPodFromInstance(context.Background(), inst, instType, nil)

			assert.Equal(t, "lq-test-type", pod.Labels[kueuectrlconst.QueueLabel])
			assert.False(t, pod.Spec.HostPID, "Instance Pod must never enable hostPID")
			assert.Nil(t, pod.Spec.ShareProcessNamespace, "Instance Pod must leave ShareProcessNamespace nil")

			require.Len(t, pod.Spec.InitContainers, 1, "SSH-enabled Instance renders stage-ssh-server initContainer")
			assert.Equal(t, "stage-ssh-server", pod.Spec.InitContainers[0].Name)
			require.Len(t, pod.Spec.Containers, 1, "SSH-enabled Instance renders only main")
			mainC := &pod.Spec.Containers[0]
			require.Equal(t, "main", mainC.Name)

			// Main container RDMA resource requests and limits.
			if c.wantRDMACount == "" {
				_, hasReq := mainC.Resources.Requests[rdmaShared]
				_, hasLim := mainC.Resources.Limits[rdmaShared]
				assert.False(t, hasReq, "main requests must not include rdma.shared")
				assert.False(t, hasLim, "main limits must not include rdma.shared")
			} else {
				reqQ, hasReq := mainC.Resources.Requests[rdmaShared]
				limQ, hasLim := mainC.Resources.Limits[rdmaShared]
				require.True(t, hasReq, "main requests must include rdma.shared")
				require.True(t, hasLim, "main limits must include rdma.shared")
				qtyEqual(t, qty(c.wantRDMACount), reqQ, "main.Resources.Requests[rdma.shared]")
				qtyEqual(t, qty(c.wantRDMACount), limQ, "main.Resources.Limits[rdma.shared]")
			}

			// Main container SecurityContext.
			require.NotNil(t, mainC.SecurityContext)
			require.NotNil(t, mainC.SecurityContext.RunAsUser)
			assert.Equal(t, int64(0), *mainC.SecurityContext.RunAsUser)
			if c.privileged {
				require.NotNil(t, mainC.SecurityContext.Privileged)
				assert.True(t, *mainC.SecurityContext.Privileged)
				assert.Nil(t, mainC.SecurityContext.Capabilities)
			} else {
				assert.Nil(t, mainC.SecurityContext.Privileged)
				if len(c.wantMainCaps) == 0 {
					assert.Nil(t, mainC.SecurityContext.Capabilities)
				} else {
					require.NotNil(t, mainC.SecurityContext.Capabilities)
					assert.Equal(t, c.wantMainCaps, mainC.SecurityContext.Capabilities.Add)
					assert.NotContains(t, mainC.SecurityContext.Capabilities.Add, core.Capability("SYS_ADMIN"))
					assert.NotContains(t, mainC.SecurityContext.Capabilities.Add, core.Capability("SYS_PTRACE"))
				}
			}

			// Verify postStart capability flags match main SecurityContext.
			require.NotNil(t, mainC.Lifecycle)
			require.NotNil(t, mainC.Lifecycle.PostStart)
			require.NotNil(t, mainC.Lifecycle.PostStart.Exec)
			cmd := mainC.Lifecycle.PostStart.Exec.Command
			switch {
			case c.privileged:
				assert.Contains(t, cmd, "--privileged")
				assert.NotContains(t, cmd, "--keep-caps")
			case c.wantRDMACount != "":
				assert.NotContains(t, cmd, "--privileged")
				assert.Contains(t, cmd, "--keep-caps")
				assert.Contains(t, cmd, "IPC_LOCK,SYS_RESOURCE")
			default:
				assert.NotContains(t, cmd, "--privileged")
				assert.NotContains(t, cmd, "--keep-caps")
			}
		})
	}
}

func TestInstance_AddContainerCapabilities(t *testing.T) {
	cases := []struct {
		name string

		initial []core.Capability
		add     []core.Capability

		want []core.Capability
	}{
		{
			name: "adds capabilities when nil",
			add:  []core.Capability{"IPC_LOCK", "SYS_RESOURCE"},
			want: []core.Capability{"IPC_LOCK", "SYS_RESOURCE"},
		},
		{
			name:    "deduplicates capabilities already present",
			initial: []core.Capability{"IPC_LOCK"},
			add:     []core.Capability{"IPC_LOCK", "SYS_RESOURCE"},
			want:    []core.Capability{"IPC_LOCK", "SYS_RESOURCE"},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sc := &core.SecurityContext{}
			if c.initial != nil {
				sc.Capabilities = &core.Capabilities{Add: append([]core.Capability(nil), c.initial...)}
			}
			addContainerCapabilities(sc, c.add...)
			require.NotNil(t, sc.Capabilities)
			assert.Equal(t, c.want, sc.Capabilities.Add)
		})
	}
}

func TestConvertPodFromInstance_UnifiedSingleContainerSSH(t *testing.T) {
	settingtest.MergeDelegatedSettings(t, map[string]string{
		"instance-general-resources-overcommit": "false",
	})

	visRes := nodefeature.GetAcceleratableResourceName(
		nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeVisibility,
	)

	assertGuaranteedQoS := func(t *testing.T, pod *core.Pod) {
		t.Helper()
		checkCtr := func(c *core.Container) {
			for _, resName := range []core.ResourceName{core.ResourceCPU, core.ResourceMemory} {
				req, hasReq := c.Resources.Requests[resName]
				lim, hasLim := c.Resources.Limits[resName]
				require.Truef(t, hasReq, "container %s missing request %s", c.Name, resName)
				require.Truef(t, hasLim, "container %s missing limit %s", c.Name, resName)
				assert.Positivef(t, req.MilliValue(), "container %s request %s must be > 0", c.Name, resName)
				qtyEqual(t, lim, req, fmt.Sprintf("%s.%s", c.Name, resName))
			}
		}
		for i := range pod.Spec.InitContainers {
			checkCtr(&pod.Spec.InitContainers[i])
		}
		for i := range pod.Spec.Containers {
			checkCtr(&pod.Spec.Containers[i])
		}
	}

	assertNoVisibility := func(t *testing.T, pod *core.Pod) {
		t.Helper()
		for i := range pod.Spec.InitContainers {
			_, hasLim := pod.Spec.InitContainers[i].Resources.Limits[visRes]
			_, hasReq := pod.Spec.InitContainers[i].Resources.Requests[visRes]
			assert.False(t, hasLim, "initContainer must not request visibility limit")
			assert.False(t, hasReq, "initContainer must not request visibility request")
		}
		for i := range pod.Spec.Containers {
			_, hasLim := pod.Spec.Containers[i].Resources.Limits[visRes]
			_, hasReq := pod.Spec.Containers[i].Resources.Requests[visRes]
			assert.False(t, hasLim, "container must not request visibility limit")
			assert.False(t, hasReq, "container must not request visibility request")
		}
	}

	assertNoAdminPtrace := func(t *testing.T, pod *core.Pod) {
		t.Helper()
		checkCaps := func(c *core.Container) {
			if c.SecurityContext != nil && c.SecurityContext.Capabilities != nil {
				assert.NotContains(t, c.SecurityContext.Capabilities.Add, core.Capability("SYS_ADMIN"))
				assert.NotContains(t, c.SecurityContext.Capabilities.Add, core.Capability("SYS_PTRACE"))
			}
		}
		for i := range pod.Spec.InitContainers {
			checkCaps(&pod.Spec.InitContainers[i])
		}
		for i := range pod.Spec.Containers {
			checkCaps(&pod.Spec.Containers[i])
		}
	}

	assertTCP22Probe := func(t *testing.T, p *core.Probe, period, fail, timeout int32, label string) {
		t.Helper()
		require.NotNilf(t, p, "%s must be set", label)
		require.NotNilf(t, p.TCPSocket, "%s must be TCP probe", label)
		assert.Equalf(t, intstr.FromInt32(22), p.TCPSocket.Port, "%s port", label)
		assert.Equalf(t, period, p.PeriodSeconds, "%s PeriodSeconds", label)
		assert.Equalf(t, fail, p.FailureThreshold, "%s FailureThreshold", label)
		assert.Equalf(t, timeout, p.TimeoutSeconds, "%s TimeoutSeconds", label)
	}

	qtyPtr := func(s string) *resource.Quantity {
		q := qty(s)
		return &q
	}

	cases := []struct {
		name string

		sshKey         *core.LocalObjectReference
		volumeMount    string
		privileged     bool
		iface          *resource.Quantity
		acceleratable  bool
		allocatorMode  workercore.DeviceAllocatorMode
		sliceable      bool
		memPct         int32
		coresPct       int32
		partProfile    string
		command        []string
		wantSSH        bool
		wantPostStart  []string
		wantGuaranteed bool
	}{
		{
			name:          "CPU-only SSH Instance",
			sshKey:        &core.LocalObjectReference{Name: "my-ssh-key"},
			volumeMount:   "/workspace",
			command:       []string{"sleep", "infinity"},
			wantSSH:       true,
			wantPostStart: []string{"/var/run/gpustack/ssh/gpustack-sshd", "serve", "--daemonize", "--workspace", "/workspace"},
		},
		{
			name:           "Managed Exclusive accelerated SSH Instance",
			sshKey:         &core.LocalObjectReference{Name: "my-ssh-key"},
			volumeMount:    "/workspace",
			acceleratable:  true,
			allocatorMode:  workercore.DeviceAllocatorModeManaged,
			wantSSH:        true,
			wantPostStart:  []string{"/var/run/gpustack/ssh/gpustack-sshd", "serve", "--daemonize", "--workspace", "/workspace"},
			wantGuaranteed: true,
		},
		{
			name:           "Managed Sliced accelerated SSH Instance",
			sshKey:         &core.LocalObjectReference{Name: "my-ssh-key"},
			volumeMount:    "/workspace",
			acceleratable:  true,
			allocatorMode:  workercore.DeviceAllocatorModeManaged,
			sliceable:      true,
			memPct:         60,
			coresPct:       100,
			wantSSH:        true,
			wantPostStart:  []string{"/var/run/gpustack/ssh/gpustack-sshd", "serve", "--daemonize", "--workspace", "/workspace"},
			wantGuaranteed: true,
		},
		{
			name:           "Managed Partitioned accelerated SSH Instance",
			sshKey:         &core.LocalObjectReference{Name: "my-ssh-key"},
			volumeMount:    "/workspace",
			acceleratable:  true,
			allocatorMode:  workercore.DeviceAllocatorModeManaged,
			partProfile:    "3g.40gb",
			wantSSH:        true,
			wantPostStart:  []string{"/var/run/gpustack/ssh/gpustack-sshd", "serve", "--daemonize", "--workspace", "/workspace"},
			wantGuaranteed: true,
		},
		{
			name:           "External Exclusive accelerated SSH Instance",
			sshKey:         &core.LocalObjectReference{Name: "my-ssh-key"},
			volumeMount:    "/workspace",
			acceleratable:  true,
			allocatorMode:  workercore.DeviceAllocatorModeExternal,
			wantSSH:        true,
			wantPostStart:  []string{"/var/run/gpustack/ssh/gpustack-sshd", "serve", "--daemonize", "--workspace", "/workspace"},
			wantGuaranteed: true,
		},
		{
			name:          "RDMA + SSH Instance",
			sshKey:        &core.LocalObjectReference{Name: "my-ssh-key"},
			volumeMount:   "/work",
			iface:         qtyPtr("2"),
			acceleratable: true,
			allocatorMode: workercore.DeviceAllocatorModeManaged,
			wantSSH:       true,
			wantPostStart: []string{
				"/var/run/gpustack/ssh/gpustack-sshd",
				"serve",
				"--daemonize",
				"--workspace", "/work",
				"--keep-caps", "IPC_LOCK,SYS_RESOURCE",
			},
			wantGuaranteed: true,
		},
		{
			name:          "Privileged + SSH Instance",
			sshKey:        &core.LocalObjectReference{Name: "my-ssh-key"},
			volumeMount:   "/workspace",
			privileged:    true,
			acceleratable: true,
			allocatorMode: workercore.DeviceAllocatorModeManaged,
			wantSSH:       true,
			wantPostStart: []string{
				"/var/run/gpustack/ssh/gpustack-sshd",
				"serve",
				"--daemonize",
				"--workspace", "/workspace",
				"--privileged",
			},
		},
		{
			name:          "Privileged + RDMA + SSH Instance (--privileged wins over --keep-caps)",
			sshKey:        &core.LocalObjectReference{Name: "my-ssh-key"},
			volumeMount:   "/workspace",
			privileged:    true,
			iface:         qtyPtr("2"),
			acceleratable: true,
			allocatorMode: workercore.DeviceAllocatorModeManaged,
			wantSSH:       true,
			wantPostStart: []string{
				"/var/run/gpustack/ssh/gpustack-sshd",
				"serve",
				"--daemonize",
				"--workspace", "/workspace",
				"--privileged",
			},
		},
		{
			name:        "Non-SSH Instance (nil SSHPublicKey)",
			sshKey:      nil,
			volumeMount: "/workspace",
			wantSSH:     false,
		},
		{
			name:        "Non-SSH Instance (empty SSHPublicKey.Name)",
			sshKey:      &core.LocalObjectReference{Name: ""},
			volumeMount: "/workspace",
			wantSSH:     false,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cli := buildInstanceClient()
			r := &InstanceReconciler{Client: cli, APIReader: cli}

			inst := &workercore.Instance{
				ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: "inst", UID: types.UID("uid-1")},
				Spec: workercore.InstanceSpec{
					Type: "pool-a",
					InstanceTemplate: workercore.InstanceTemplate{
						Image:           "ubuntu:24.04",
						ImagePullPolicy: core.PullIfNotPresent,
						Command:         c.command,
						VolumeMount:     c.volumeMount,
						Privileged:      c.privileged,
						Resources: &workercore.InstanceResources{
							CPU:                               qty("4"),
							RAM:                               qty("16Gi"),
							LocalStorage:                      qty("32Gi"),
							Interface:                         c.iface,
							AcceleratorSlicedMemoryPercentage: c.memPct,
							AcceleratorSlicedCoresPercentage:  c.coresPct,
							AcceleratorPartitionedProfile:     c.partProfile,
						},
					},
					SSHPublicKey: c.sshKey,
					Volume: workercore.InstanceVolume{
						Ephemeral: &workercore.InstanceEphemeralVolume{Capacity: qty("10Gi")},
					},
				},
			}
			instType := &worker.InstanceType{
				ObjectMeta: meta.ObjectMeta{Name: "pool-a"},
				Spec:       workercore.InstanceTypeSpec{Acceleratable: c.acceleratable},
				Status:     workercore.InstanceTypeStatus{Entrance: "lq-pool-a"},
			}
			if c.acceleratable {
				inst.Spec.Resources.Accelerator = qtyPtr("1")
				detail := slicedDetail(nodefeature.ManufacturerNVIDIA, c.sliceable)
				detail.AllocatorMode = c.allocatorMode
				instType.Status.Detail = detail
			}

			pod := r.convertPodFromInstance(context.Background(), inst, instType, nil)

			assert.Nil(t, pod.Spec.ShareProcessNamespace, "ShareProcessNamespace must always be nil")
			assertNoVisibility(t, pod)
			assertNoAdminPtrace(t, pod)
			require.Len(t, pod.Spec.Containers, 1, "Pod must always run a single main container")
			mainC := &pod.Spec.Containers[0]
			assert.Equal(t, "main", mainC.Name)
			assert.Equal(t, c.command, mainC.Command)

			if !c.wantSSH {
				assert.Empty(t, pod.Spec.InitContainers)
				for _, v := range pod.Spec.Volumes {
					assert.NotEqual(t, "ssh-server", v.Name)
					assert.NotEqual(t, "sshd-authorized-keys", v.Name)
				}
				for _, vm := range mainC.VolumeMounts {
					assert.NotEqual(t, "ssh-server", vm.Name)
					assert.NotEqual(t, "sshd-authorized-keys", vm.Name)
				}
				assert.Nil(t, mainC.Lifecycle)
				assert.Nil(t, mainC.StartupProbe)
				assert.Nil(t, mainC.ReadinessProbe)
				assert.Nil(t, mainC.LivenessProbe)
				return
			}

			require.Len(t, pod.Spec.InitContainers, 1)
			initC := &pod.Spec.InitContainers[0]
			assert.Equal(t, "stage-ssh-server", initC.Name)
			assert.Equal(t, "gpustack/ssh-server:v2.0.0", initC.Image)
			assert.Equal(t, core.PullIfNotPresent, initC.ImagePullPolicy)
			assert.Equal(t, []string{"/gpustack-sshd", "stage", "--dest", "/var/run/gpustack/ssh"}, initC.Command)
			assertResourceList(t, core.ResourceList{
				core.ResourceCPU:    qty("10m"),
				core.ResourceMemory: qty("16Mi"),
			}, initC.Resources.Requests, "stage-ssh-server requests")
			assertResourceList(t, core.ResourceList{
				core.ResourceCPU:    qty("10m"),
				core.ResourceMemory: qty("16Mi"),
			}, initC.Resources.Limits, "stage-ssh-server limits")
			assert.Equal(t, []core.VolumeMount{{
				Name:      "ssh-server",
				MountPath: "/var/run/gpustack/ssh",
			}}, initC.VolumeMounts)

			var sshServerVol, authKeysVol *core.Volume
			for i := range pod.Spec.Volumes {
				switch pod.Spec.Volumes[i].Name {
				case "ssh-server":
					sshServerVol = &pod.Spec.Volumes[i]
				case "sshd-authorized-keys":
					authKeysVol = &pod.Spec.Volumes[i]
				}
			}
			require.NotNil(t, sshServerVol)
			require.NotNil(t, sshServerVol.EmptyDir)
			require.NotNil(t, sshServerVol.EmptyDir.SizeLimit)
			qtyEqual(t, qty("64Mi"), *sshServerVol.EmptyDir.SizeLimit, "ssh-server emptyDir SizeLimit")

			require.NotNil(t, authKeysVol)
			require.NotNil(t, authKeysVol.Secret)
			assert.Equal(t, c.sshKey.Name, authKeysVol.Secret.SecretName)
			assert.Equal(t, ptr.To[int32](0o600), authKeysVol.Secret.DefaultMode)

			assert.Contains(t, mainC.VolumeMounts, core.VolumeMount{
				Name:      "ssh-server",
				MountPath: "/var/run/gpustack/ssh",
				ReadOnly:  true,
			})
			assert.Contains(t, mainC.VolumeMounts, core.VolumeMount{
				Name:      "sshd-authorized-keys",
				MountPath: "/var/run/sshd-authorized-keys",
				ReadOnly:  true,
			})

			require.NotNil(t, mainC.Lifecycle)
			require.NotNil(t, mainC.Lifecycle.PostStart)
			require.NotNil(t, mainC.Lifecycle.PostStart.Exec)
			assert.Equal(t, c.wantPostStart, mainC.Lifecycle.PostStart.Exec.Command)

			assertTCP22Probe(t, mainC.StartupProbe, 1, 30, 1, "StartupProbe")
			assertTCP22Probe(t, mainC.ReadinessProbe, 5, 3, 1, "ReadinessProbe")
			assertTCP22Probe(t, mainC.LivenessProbe, 15, 3, 2, "LivenessProbe")

			if c.wantGuaranteed {
				assertGuaranteedQoS(t, pod)
			}
		})
	}
}
