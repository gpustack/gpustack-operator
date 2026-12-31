package worker

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	kueuectrlconst "sigs.k8s.io/kueue/pkg/controller/constants"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/kubeclients/kubernetes/scheme"
	"gpustack.ai/gpustack/pkg/nodefeature"
)

const testLocalQueueName = "test-lq"

func newPodWebhook(objs ...ctrlcli.Object) *PodWebhook {
	cli := ctrlfake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjects(objs...).
		Build()
	return &PodWebhook{Client: cli, APIReader: cli}
}

// slicedPod builds a queue-routed Pod whose single container requests the given
// (parsed) resources in both Requests and Limits.
func slicedPod(requests map[core.ResourceName]string) *core.Pod {
	rl := core.ResourceList{}
	for n, v := range requests {
		rl[n] = resource.MustParse(v)
	}
	return &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Namespace: "default",
			Name:      "p",
			Labels:    map[string]string{kueuectrlconst.QueueLabel: testLocalQueueName},
		},
		Spec: core.PodSpec{
			Containers: []core.Container{
				{Name: "main", Resources: core.ResourceRequirements{Requests: rl, Limits: rl.DeepCopy()}},
			},
		},
	}
}

// instanceTypeWithEntrance builds the operator-owned InstanceType that fronts
// testLocalQueueName, carrying the observed per-card VRAM (Status.Detail.Memory) the webhook
// reverse-looks-up by the queue-entrance label the Default webhook stamps. An empty memory models
// the not-yet-ready state (Detail not computed).
func instanceTypeWithEntrance(memory string) *workercore.InstanceType {
	it := &workercore.InstanceType{
		ObjectMeta: meta.ObjectMeta{
			Name:   "it-" + testLocalQueueName,
			Labels: map[string]string{QueueEntranceLabelKey: testLocalQueueName},
		},
	}
	it.Status.Detail.Memory = memory
	return it
}

// instanceTypeWithPhysicalProfiles builds the fronting InstanceType a partition request reads: a
// computed Detail (a non-empty Manufacturer marks it ready) carrying the per-card VRAM and the
// pool's aggregated partition profile inventory (name → per-instance MemoryMib + pool ceiling Count).
func instanceTypeWithPhysicalProfiles(
	memory string, profiles ...workercore.AcceleratorSlicedPhysicalDetailProfile,
) *workercore.InstanceType {
	it := instanceTypeWithEntrance(memory)
	it.Status.Detail.Manufacturer = nodefeature.ManufacturerNVIDIA
	it.Status.Detail.SlicedDetail.Physical.Profiles = profiles
	return it
}

// physicalProfiles is the canonical H100-80GB inventory the partition tests fold against.
func physicalProfiles() []workercore.AcceleratorSlicedPhysicalDetailProfile {
	return []workercore.AcceleratorSlicedPhysicalDetailProfile{
		{Name: "1g.10gb", Count: 7, MemoryMib: 10240},
		{Name: "2g.20gb", Count: 3, MemoryMib: 20480},
	}
}

// partitionKey returns the per-profile physical-partition key for NVIDIA
// (e.g. "nvidia.com/gpu.partitioned.mig-1g.10gb").
func partitionKey(profile string) core.ResourceName {
	return nodefeature.GetAcceleratablePartitionedProfileResourceName(nodefeature.ManufacturerNVIDIA, profile)
}

func TestPodWebhook_Default(t *testing.T) {
	nvidiaBase := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeExclusive)
	names := logicalResourceNamesForBase(nvidiaBase)

	cases := []struct {
		name      string
		requests  map[core.ResourceName]string
		itMemory  string // fronting InstanceType Status.Detail.Memory; "" → no InstanceType object unless itPresent
		itPresent bool   // add a fronting InstanceType even when itMemory is empty (models Detail not ready)
		wantUnits int64  // expected .sliced.units after Default; 0 → unset
		wantCores int64  // expected .sliced.cores-percentage after Default; 0 → unchecked
		wantErr   bool
	}{
		{
			name:      "memory-percentage folds to units, cores defaults to 100",
			requests:  map[core.ResourceName]string{names.card: "1", names.memPct: "20"},
			wantUnits: 320000, // 20 × M/100
			wantCores: 100,
		},
		{
			name:      "memory-mib folds to units using the InstanceType VRAM",
			requests:  map[core.ResourceName]string{names.card: "1", names.memMib: "4096"},
			itMemory:  "40960Mi", // 40Gi card; 4Gi req = 10% = 160000 units
			wantUnits: 160000,
			wantCores: 100,
		},
		{
			name:      "explicit cores-percentage is preserved",
			requests:  map[core.ResourceName]string{names.card: "1", names.memPct: "20", names.coresPct: "50"},
			wantUnits: 320000,
			wantCores: 50,
		},
		{
			name:      "client-supplied units is recomputed from memory (not trusted)",
			requests:  map[core.ResourceName]string{names.card: "1", names.memPct: "20", names.units: "999"},
			wantUnits: 320000, // 20 × M/100 overwrites the forged 999
			wantCores: 100,
		},
		{
			name:      "no memory leaves units unset",
			requests:  map[core.ResourceName]string{names.card: "1"},
			wantUnits: 0,
			wantCores: 100,
		},
		{
			name:     "memory-mib without a resolvable VRAM is rejected",
			requests: map[core.ResourceName]string{names.card: "1", names.memMib: "4096"},
			wantErr:  true,
		},
		{
			name:      "memory-mib rejected as retryable when Detail not ready",
			requests:  map[core.ResourceName]string{names.card: "1", names.memMib: "4096"},
			itPresent: true, // InstanceType exists but Status.Detail.Memory is empty
			wantErr:   true,
		},
		{
			name:     "memory-percentage over 100 is rejected (no overflow)",
			requests: map[core.ResourceName]string{names.card: "1", names.memPct: "200"},
			wantErr:  true,
		},
		{
			name:     "memory-mib over the per-card VRAM is rejected",
			requests: map[core.ResourceName]string{names.card: "1", names.memMib: "81920"},
			itMemory: "40960Mi", // 40Gi card; a 80Gi request cannot fit one card
			wantErr:  true,
		},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			var objs []ctrlcli.Object
			if c.itMemory != "" || c.itPresent {
				objs = append(objs, instanceTypeWithEntrance(c.itMemory))
			}
			w := newPodWebhook(objs...)
			pod := slicedPod(c.requests)

			err := w.Default(context.Background(), pod)
			if c.wantErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)

			ctr := &pod.Spec.Containers[0]
			if c.wantUnits == 0 {
				_, ok := ctr.Resources.Requests[names.units]
				assert.False(t, ok, "units should be unset")
			} else {
				reqUnits := ctr.Resources.Requests[names.units]
				limUnits := ctr.Resources.Limits[names.units]
				assert.Equal(t, c.wantUnits, reqUnits.Value(), "units request")
				assert.Equal(t, c.wantUnits, limUnits.Value(), "units limit")
			}
			if c.wantCores != 0 {
				reqCores := ctr.Resources.Requests[names.coresPct]
				assert.Equal(t, c.wantCores, reqCores.Value(), "cores-percentage")
			}
		})
	}
}

func TestPodWebhook_ValidateCreate(t *testing.T) {
	nvidiaBase := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeExclusive)
	names := logicalResourceNamesForBase(nvidiaBase)
	nvidiaShared := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeShared)

	cases := []struct {
		name     string
		requests map[core.ResourceName]string
		wantErr  bool
	}{
		{
			name:     "memory-percentage with compute headroom allowed",
			requests: map[core.ResourceName]string{names.card: "1", names.memPct: "20", names.coresPct: "100"},
		},
		{
			name:     "memory-percentage without cores allowed",
			requests: map[core.ResourceName]string{names.card: "1", names.memPct: "20"},
		},
		{
			name:     "memory-mib allowed",
			requests: map[core.ResourceName]string{names.card: "1", names.memMib: "4096", names.coresPct: "100"},
		},
		{
			name:     "only .sliced rejected",
			requests: map[core.ResourceName]string{names.card: "1"},
			wantErr:  true,
		},
		{
			name:     ".sliced plus units but no memory rejected",
			requests: map[core.ResourceName]string{names.card: "1", names.units: "320000", names.coresPct: "100"},
			wantErr:  true,
		},
		{
			name:     "units-only request without the .sliced card rejected",
			requests: map[core.ResourceName]string{names.units: "320000"},
			wantErr:  true,
		},
		{
			name:     "memory-percentage over 100 rejected",
			requests: map[core.ResourceName]string{names.card: "1", names.memPct: "200", names.coresPct: "100"},
			wantErr:  true,
		},
		{
			name:     "both memory keys rejected",
			requests: map[core.ResourceName]string{names.card: "1", names.memPct: "20", names.memMib: "4096", names.coresPct: "100"},
			wantErr:  true,
		},
		{
			name:     "cores smaller than memory allowed",
			requests: map[core.ResourceName]string{names.card: "1", names.memPct: "50", names.coresPct: "20"},
		},
		{
			name:     "non-positive memory-percentage rejected",
			requests: map[core.ResourceName]string{names.card: "1", names.memPct: "0", names.coresPct: "100"},
			wantErr:  true,
		},
		{
			name:     "sliced sub-resource without the .sliced card rejected",
			requests: map[core.ResourceName]string{names.memPct: "20"},
			wantErr:  true,
		},
		{
			name:     "exclusive only allowed",
			requests: map[core.ResourceName]string{nvidiaBase: "1"},
		},
		{
			name:     "exclusive and sliced together rejected",
			requests: map[core.ResourceName]string{nvidiaBase: "1", names.card: "1", names.memPct: "20"},
			wantErr:  true,
		},
		{
			name:     "shared and sliced together rejected",
			requests: map[core.ResourceName]string{nvidiaShared: "1", names.card: "1", names.memPct: "20"},
			wantErr:  true,
		},
		{
			name:     "exclusive and shared together rejected",
			requests: map[core.ResourceName]string{nvidiaBase: "1", nvidiaShared: "1"},
			wantErr:  true,
		},
		{
			// Rule 2: multi-card logical slicing is deferred, so the card key is capped at 1
			// at admission rather than failing inside Allocate after scheduling.
			name:     "two logically sliced cards rejected",
			requests: map[core.ResourceName]string{names.card: "2", names.memPct: "20"},
			wantErr:  true,
		},
		{
			// A fractional quantity must not round up to a passing 1.
			name:     "a fractional sliced card count rejected",
			requests: map[core.ResourceName]string{names.card: "1m", names.memPct: "20"},
			wantErr:  true,
		},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			w := newPodWebhook()
			pod := slicedPod(c.requests)

			_, err := w.ValidateCreate(context.Background(), pod)
			if c.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestPodWebhook_DefaultPartitioned(t *testing.T) {
	nvidiaBase := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeExclusive)
	names := logicalResourceNamesForBase(nvidiaBase)
	pnames := partitionResourceNamesForBase(nvidiaBase)
	profileKey := partitionKey("1g.10gb")
	unknownKey := partitionKey("9g.99gb")

	cases := []struct {
		name      string
		requests  map[core.ResourceName]string
		it        *workercore.InstanceType
		wantUnits int64
		wantErr   bool
	}{
		{
			// 10Gi / 80Gi x D = D/8 = 200000, identical to a logical .sliced.memory-mib: 10Gi request.
			name:      "profile folds units from its VRAM",
			requests:  map[core.ResourceName]string{pnames.card: "1", profileKey: "1"},
			it:        instanceTypeWithPhysicalProfiles("81920Mi", physicalProfiles()...),
			wantUnits: 200000,
		},
		{
			name:     "unknown profile rejected",
			requests: map[core.ResourceName]string{pnames.card: "1", unknownKey: "1"},
			it:       instanceTypeWithPhysicalProfiles("81920Mi", physicalProfiles()...),
			wantErr:  true,
		},
		{
			name:     "detail not ready rejected (retryable)",
			requests: map[core.ResourceName]string{pnames.card: "1", profileKey: "1"},
			it:       instanceTypeWithEntrance("81920Mi"), // Manufacturer empty -> not ready
			wantErr:  true,
		},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			w := newPodWebhook(c.it)
			pod := slicedPod(c.requests)

			err := w.Default(context.Background(), pod)
			if c.wantErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)

			ctr := &pod.Spec.Containers[0]
			reqUnits := ctr.Resources.Requests[pnames.units]
			limUnits := ctr.Resources.Limits[pnames.units]
			assert.Equal(t, c.wantUnits, reqUnits.Value(), "partitioned units request")
			assert.Equal(t, c.wantUnits, limUnits.Value(), "partitioned units limit")
			// A partition request takes none of the logical budget keys.
			_, hasCores := ctr.Resources.Requests[names.coresPct]
			assert.False(t, hasCores, "a partition request must not default cores-percentage")
			_, hasLogicalUnits := ctr.Resources.Requests[names.units]
			assert.False(t, hasLogicalUnits, "a partition request must not fold the logical units key")
		})
	}
}

// TestPodWebhook_PartitionedUnitsParity guards the non-conflict property: a partition profile
// request and a logical .sliced.memory-mib request of the profile's VRAM fold to the identical
// units value, so the two families charge the same credits for the same VRAM.
func TestPodWebhook_PartitionedUnitsParity(t *testing.T) {
	nvidiaBase := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeExclusive)
	names := logicalResourceNamesForBase(nvidiaBase)
	pnames := partitionResourceNamesForBase(nvidiaBase)

	partitionPod := slicedPod(map[core.ResourceName]string{pnames.card: "1", partitionKey("1g.10gb"): "1"})
	logicalPod := slicedPod(map[core.ResourceName]string{names.card: "1", names.memMib: "10240"}) // 10Gi
	w := newPodWebhook(instanceTypeWithPhysicalProfiles("81920Mi", physicalProfiles()...))

	assert.NoError(t, w.Default(context.Background(), partitionPod))
	assert.NoError(t, w.Default(context.Background(), logicalPod))

	partitionUnits := partitionPod.Spec.Containers[0].Resources.Requests[pnames.units]
	logicalUnits := logicalPod.Spec.Containers[0].Resources.Requests[names.units]
	assert.Equal(t, logicalUnits.Value(), partitionUnits.Value(),
		"a partition and a same-VRAM logical slice fold identically")
}

func TestPodWebhook_ValidateCreatePartitioned(t *testing.T) {
	nvidiaBase := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeExclusive)
	names := logicalResourceNamesForBase(nvidiaBase)
	pnames := partitionResourceNamesForBase(nvidiaBase)
	profileKey := partitionKey("1g.10gb")
	profileKey2 := partitionKey("2g.20gb")

	cases := []struct {
		name    string
		pod     *core.Pod
		wantErr bool
	}{
		{
			name: "one card, one profile is valid",
			pod:  slicedPod(map[core.ResourceName]string{pnames.card: "1", profileKey: "1"}),
		},
		{
			// Rule 3.
			name:    "two partitioned cards rejected",
			pod:     slicedPod(map[core.ResourceName]string{pnames.card: "2", profileKey: "1"}),
			wantErr: true,
		},
		{
			// Rule 5.
			name:    "a per-profile value of 2 rejected",
			pod:     slicedPod(map[core.ResourceName]string{pnames.card: "1", profileKey: "2"}),
			wantErr: true,
		},
		{
			name:    "a profile key without the card key rejected",
			pod:     slicedPod(map[core.ResourceName]string{profileKey: "1"}),
			wantErr: true,
		},
		{
			// Rule 4 at container scope: a card key with no profile has no hardware shape.
			name:    "the card key alone rejected",
			pod:     slicedPod(map[core.ResourceName]string{pnames.card: "1"}),
			wantErr: true,
		},
		{
			// Rule 4.
			name:    "two profiles on one container rejected",
			pod:     slicedPod(map[core.ResourceName]string{pnames.card: "1", profileKey: "1", profileKey2: "1"}),
			wantErr: true,
		},
		{
			// Rule 1: the partition and logical families are mutually exclusive Pod-wide, which
			// subsumes the per-container branch this replaces.
			name:    "a partition plus a logical memory key rejected",
			pod:     slicedPod(map[core.ResourceName]string{pnames.card: "1", profileKey: "1", names.memMib: "4096"}),
			wantErr: true,
		},
		{
			// Rules 4 and 6.
			name:    "two containers naming different profiles rejected",
			pod:     twoProfilePod(pnames.card, profileKey, profileKey2),
			wantErr: true,
		},
		{
			name: "a partition on an init container alone is valid",
			pod:  initContainerPod(map[core.ResourceName]string{pnames.card: "1", profileKey: "1"}),
		},
		{
			// Rule 5 on the init path too: init containers are validated, not skipped.
			name:    "a per-profile value of 2 on an init container rejected",
			pod:     initContainerPod(map[core.ResourceName]string{pnames.card: "1", profileKey: "2"}),
			wantErr: true,
		},
		{
			// Rules 1 (two families) and 1 again (two groups).
			name:    "an init-container partition plus an app-container exclusive rejected",
			pod:     initPartitionPlusAppExclusivePod(pnames.card, profileKey, nvidiaBase),
			wantErr: true,
		},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			w := newPodWebhook()
			_, err := w.ValidateCreate(context.Background(), c.pod)
			if c.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// TestPodWebhook_CardCountRejectionsAreDistinct pins that the three "exactly 1" rules read as
// three different problems: a logical slice count names the deferral, a partition card count
// names the one-Pod-per-instance shape, and a per-profile count names the instance. A shared
// message would send an operator looking at the wrong key.
func TestPodWebhook_CardCountRejectionsAreDistinct(t *testing.T) {
	nvidiaBase := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeExclusive)
	names := logicalResourceNamesForBase(nvidiaBase)
	pnames := partitionResourceNamesForBase(nvidiaBase)
	profileKey := partitionKey("1g.10gb")
	w := newPodWebhook()

	messageFor := func(requests map[core.ResourceName]string) string {
		_, err := w.ValidateCreate(context.Background(), slicedPod(requests))
		if !assert.Error(t, err) {
			return ""
		}
		return err.Error()
	}

	sliced := messageFor(map[core.ResourceName]string{names.card: "2", names.memPct: "20"})
	partitioned := messageFor(map[core.ResourceName]string{pnames.card: "2", profileKey: "1"})
	profile := messageFor(map[core.ResourceName]string{pnames.card: "1", profileKey: "2"})

	assert.Contains(t, sliced, "multi-card logical slicing is not supported yet")
	assert.Contains(t, partitioned, "one Pod per instance")
	assert.Contains(t, profile, "exactly 1 instance")
	assert.NotEqual(t, sliced, partitioned)
	assert.NotEqual(t, partitioned, profile)
}

// TestPodWebhook_ClaimsConfinedToOneContainerGroup pins rule 1's group half. Two claims in
// different lifetime groups coexist rather than succeed one another — the kubelet keeps a
// finished init container's devices in its Pod record for the Pod's whole life — while the
// scheduler charges the Pod only max(sum init, sum app) per key. The node would then
// over-advertise by exactly one slot and the next tenant would fail terminally.
func TestPodWebhook_ClaimsConfinedToOneContainerGroup(t *testing.T) {
	nvidiaBase := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeExclusive)

	claim := core.ResourceList{nvidiaBase: resource.MustParse("1")}
	both := &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Namespace: "default", Name: "p",
			Labels: map[string]string{kueuectrlconst.QueueLabel: testLocalQueueName},
		},
		Spec: core.PodSpec{
			InitContainers: []core.Container{
				{Name: "init", Resources: core.ResourceRequirements{Requests: claim, Limits: claim.DeepCopy()}},
			},
			Containers: []core.Container{
				{Name: "main", Resources: core.ResourceRequirements{Requests: claim.DeepCopy(), Limits: claim.DeepCopy()}},
			},
		},
	}

	w := newPodWebhook()
	_, err := w.ValidateCreate(context.Background(), both)
	assert.Error(t, err, "the same family claimed in both groups must be rejected")
	assert.Contains(t, err.Error(), "spec.initContainers",
		"the rejection must name the group that has to give up its request")

	// The same claim in one group alone is fine.
	initOnly := both.DeepCopy()
	initOnly.Spec.Containers[0].Resources = core.ResourceRequirements{}
	_, err = w.ValidateCreate(context.Background(), initOnly)
	assert.NoError(t, err)
}

// TestPodWebhook_RestartableInitContainerMayNotClaim pins rule 7: a native sidecar starts during
// the init phase and keeps running, so it overlaps every later init container as well as every
// app container and can belong to neither group.
func TestPodWebhook_RestartableInitContainerMayNotClaim(t *testing.T) {
	nvidiaBase := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeExclusive)
	visibility := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeVisibility)
	always := core.ContainerRestartPolicyAlways

	newPod := func(rl core.ResourceList) *core.Pod {
		return &core.Pod{
			ObjectMeta: meta.ObjectMeta{
				Namespace: "default", Name: "p",
				Labels: map[string]string{kueuectrlconst.QueueLabel: testLocalQueueName},
			},
			Spec: core.PodSpec{
				InitContainers: []core.Container{{
					Name: "sidecar", RestartPolicy: &always,
					Resources: core.ResourceRequirements{Requests: rl, Limits: rl.DeepCopy()},
				}},
				Containers: []core.Container{{Name: "main"}},
			},
		}
	}

	w := newPodWebhook()
	_, err := w.ValidateCreate(context.Background(), newPod(core.ResourceList{nvidiaBase: resource.MustParse("1")}))
	assert.Error(t, err, "a restartable init container may not request an accelerator")

	// The visibility resource is deliberately outside the accelerator families, so the SSH
	// sidecar shape stays admissible wherever it runs.
	_, err = w.ValidateCreate(context.Background(), newPod(core.ResourceList{visibility: resource.MustParse("1")}))
	assert.NoError(t, err, "the visibility resource is not an accelerator family")
}

// TestPodWebhook_AtMostOneSlicingContainer pins rule 6: two containers of the claiming group each
// requesting a slicing family is rejected, while two exclusive containers stay allowed.
func TestPodWebhook_AtMostOneSlicingContainer(t *testing.T) {
	nvidiaBase := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeExclusive)
	names := logicalResourceNamesForBase(nvidiaBase)

	twoContainers := func(a, b core.ResourceList) *core.Pod {
		return &core.Pod{
			ObjectMeta: meta.ObjectMeta{
				Namespace: "default", Name: "p",
				Labels: map[string]string{kueuectrlconst.QueueLabel: testLocalQueueName},
			},
			Spec: core.PodSpec{Containers: []core.Container{
				{Name: "main", Resources: core.ResourceRequirements{Requests: a, Limits: a.DeepCopy()}},
				{Name: "aux", Resources: core.ResourceRequirements{Requests: b, Limits: b.DeepCopy()}},
			}},
		}
	}
	slice := core.ResourceList{names.card: resource.MustParse("1"), names.memPct: resource.MustParse("20")}
	exclusive := core.ResourceList{nvidiaBase: resource.MustParse("1")}

	w := newPodWebhook()
	_, err := w.ValidateCreate(context.Background(), twoContainers(slice, slice.DeepCopy()))
	assert.Error(t, err, "two containers may not both request a slicing family")

	_, err = w.ValidateCreate(context.Background(), twoContainers(exclusive, exclusive.DeepCopy()))
	assert.NoError(t, err, "two whole-card containers stay allowed")
}

// TestPodWebhook_FoldsWhicheverGroupClaims pins that the units fold follows the claim rather than
// the container field: a logical slice requested on an init container is folded, which the
// app-container-only fold this replaces silently skipped.
func TestPodWebhook_FoldsWhicheverGroupClaims(t *testing.T) {
	nvidiaBase := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeExclusive)
	names := logicalResourceNamesForBase(nvidiaBase)

	pod := initContainerPod(map[core.ResourceName]string{names.card: "1", names.memPct: "20"})
	w := newPodWebhook()
	assert.NoError(t, w.Default(context.Background(), pod))

	init := &pod.Spec.InitContainers[0]
	units := init.Resources.Requests[names.units]
	cores := init.Resources.Requests[names.coresPct]
	assert.Equal(t, int64(320000), units.Value(), "units folded on the claiming init container")
	assert.Equal(t, int64(100), cores.Value(), "cores defaulted on the claiming init container")
}

// TestPodWebhook_PartitionProfileMissingMemoryIsRetryable pins that a partition profile present in
// the fronting InstanceType's inventory but with MemoryMib not yet populated (partial detail during
// detection / rollout skew) yields a retryable not-ready error from Default, not a permanent
// zero-units rejection.
func TestPodWebhook_PartitionProfileMissingMemoryIsRetryable(t *testing.T) {
	nvidiaBase := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeExclusive)
	pnames := partitionResourceNamesForBase(nvidiaBase)

	// The profile is offered but its per-instance MemoryMib is still 0 (detail not fully computed).
	it := instanceTypeWithPhysicalProfiles("81920Mi",
		workercore.AcceleratorSlicedPhysicalDetailProfile{Name: "1g.10gb", Count: 7, MemoryMib: 0})
	w := newPodWebhook(it)

	pod := slicedPod(map[core.ResourceName]string{pnames.card: "1", partitionKey("1g.10gb"): "1"})
	err := w.Default(context.Background(), pod)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "not ready",
		"a partition profile with MemoryMib==0 must be a retryable not-ready rejection, not a permanent zero-units error")
}

// twoProfilePod builds a Pod whose two app containers each name a distinct partition profile — the
// unattributable multi-profile shape ValidateCreate rejects.
func twoProfilePod(card, profileA, profileB core.ResourceName) *core.Pod {
	rlA := core.ResourceList{card: resource.MustParse("1"), profileA: resource.MustParse("1")}
	rlB := core.ResourceList{card: resource.MustParse("1"), profileB: resource.MustParse("1")}
	return &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Namespace: "default", Name: "p",
			Labels: map[string]string{kueuectrlconst.QueueLabel: testLocalQueueName},
		},
		Spec: core.PodSpec{
			Containers: []core.Container{
				{Name: "main", Resources: core.ResourceRequirements{Requests: rlA, Limits: rlA.DeepCopy()}},
				{Name: "aux", Resources: core.ResourceRequirements{Requests: rlB, Limits: rlB.DeepCopy()}},
			},
		},
	}
}

// initContainerPod builds a queue-routed Pod whose accelerator request lives on a plain (not
// restartable) init container, so the webhook must validate and fold init containers too.
func initContainerPod(requests map[core.ResourceName]string) *core.Pod {
	rl := core.ResourceList{}
	for n, v := range requests {
		rl[n] = resource.MustParse(v)
	}
	return &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Namespace: "default", Name: "p",
			Labels: map[string]string{kueuectrlconst.QueueLabel: testLocalQueueName},
		},
		Spec: core.PodSpec{
			InitContainers: []core.Container{
				{Name: "init", Resources: core.ResourceRequirements{Requests: rl, Limits: rl.DeepCopy()}},
			},
			Containers: []core.Container{{Name: "main"}},
		},
	}
}

// initPartitionPlusAppExclusivePod builds a Pod with a partition request on an init container and a
// whole-card exclusive request on an app container — two families across two container groups.
func initPartitionPlusAppExclusivePod(card, profileKey, exclusiveKey core.ResourceName) *core.Pod {
	initRL := core.ResourceList{card: resource.MustParse("1"), profileKey: resource.MustParse("1")}
	appRL := core.ResourceList{exclusiveKey: resource.MustParse("1")}
	return &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Namespace: "default", Name: "p",
			Labels: map[string]string{kueuectrlconst.QueueLabel: testLocalQueueName},
		},
		Spec: core.PodSpec{
			InitContainers: []core.Container{
				{Name: "init", Resources: core.ResourceRequirements{Requests: initRL, Limits: initRL.DeepCopy()}},
			},
			Containers: []core.Container{
				{Name: "main", Resources: core.ResourceRequirements{Requests: appRL, Limits: appRL.DeepCopy()}},
			},
		},
	}
}

// slicedPodWithSidecar builds the two-container shape the InstanceReconciler emits
// for an SSH-enabled sliced Instance once the accelerator is colocated on `main`:
// the sliced request lives on `main`, and the `sshd` sidecar carries no accelerator
// resource. The webhook iterates all containers, so it must still default and admit
// the sliced request wherever it lands.
func slicedPodWithSidecar(requests map[core.ResourceName]string) *core.Pod {
	rl := core.ResourceList{}
	for n, v := range requests {
		rl[n] = resource.MustParse(v)
	}
	return &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Namespace: "default",
			Name:      "p",
			Labels:    map[string]string{kueuectrlconst.QueueLabel: testLocalQueueName},
		},
		Spec: core.PodSpec{
			Containers: []core.Container{
				{Name: "main", Resources: core.ResourceRequirements{Requests: rl, Limits: rl.DeepCopy()}},
				{Name: "sshd"},
			},
		},
	}
}

// TestPodWebhook_SlicedRequestOnMainWithSidecar guards that after the accelerator is
// colocated on `main`, the Pod webhook still folds .sliced.units on `main` and admits
// the main(sliced) + sshd(no accelerator) Pod — the sidecar contributes no accelerator
// mode, so podAcceleratorModes stays at one mode.
func TestPodWebhook_SlicedRequestOnMainWithSidecar(t *testing.T) {
	nvidiaBase := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeExclusive)
	names := logicalResourceNamesForBase(nvidiaBase)

	pod := slicedPodWithSidecar(map[core.ResourceName]string{names.card: "1", names.memPct: "60"})
	w := newPodWebhook()

	// Default folds units onto main (the request holder) and leaves sshd untouched.
	assert.NoError(t, w.Default(context.Background(), pod))
	main, sshd := &pod.Spec.Containers[0], &pod.Spec.Containers[1]
	units := main.Resources.Requests[names.units]
	assert.Equal(t, int64(960000), units.Value(), "units folded on main (60 × M/100)")
	assert.Empty(t, sshd.Resources.Requests, "sshd sidecar carries no resources")

	// ValidateCreate admits: only one accelerator mode (sliced) across the Pod.
	_, err := w.ValidateCreate(context.Background(), pod)
	assert.NoError(t, err)
}

// TestPodWebhook_VisibilityResourceIsNotAMode guards that the SSH sidecar's device-only
// visibility resource is outside the known-acceleratable families, so a Pod that requests a
// real sliced accelerator on `main` and the visibility resource on `sshd` still reads as a
// single accelerator mode and admits (a known-family name here would make
// podAcceleratorModes see two modes and reject the Pod).
func TestPodWebhook_VisibilityResourceIsNotAMode(t *testing.T) {
	nvidiaBase := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeExclusive)
	names := logicalResourceNamesForBase(nvidiaBase)
	visibility := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeVisibility)

	pod := slicedPodWithSidecar(map[core.ResourceName]string{names.card: "1", names.memPct: "60"})
	// sshd requests the visibility resource with the same quantity as main's card count.
	cards := resource.MustParse("1")
	pod.Spec.Containers[1].Resources = core.ResourceRequirements{
		Requests: core.ResourceList{visibility: cards},
		Limits:   core.ResourceList{visibility: cards.DeepCopy()},
	}
	w := newPodWebhook()

	_, err := w.ValidateCreate(context.Background(), pod)
	assert.NoError(t, err, "main(sliced) + sshd(visibility) is a single accelerator mode")
}

// TestPodWebhook_DefaultSharedPinsTheCardCount pins the node affinity a shared request of N >= 2
// carries. The node advertises ten shared tokens per card, so neither Kueue's flavor assignment
// nor TAS can tell a one-card node from a four-card one by the resource alone, and a Workload
// placed on too few cards is evicted and re-placed on the same flavor every time. The per-node
// card-count label every accelerated flavor and node carries is what rules those nodes out.
func TestPodWebhook_DefaultSharedPinsTheCardCount(t *testing.T) {
	sharedCard := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeShared)
	const group = "nvidia-g0"
	countKey := nodefeature.AcceleratableFeatureLabelPrefix + group + ".count"
	pin := core.NodeSelectorRequirement{Key: countKey, Operator: core.NodeSelectorOpGt, Values: []string{"1"}}
	zone := core.NodeSelectorRequirement{Key: core.LabelTopologyZone, Operator: core.NodeSelectorOpIn, Values: []string{"a"}}
	host := core.NodeSelectorRequirement{Key: core.LabelHostname, Operator: core.NodeSelectorOpNotIn, Values: []string{"h"}}

	required := func(terms ...[]core.NodeSelectorRequirement) *core.Affinity {
		sel := &core.NodeSelector{}
		for _, t := range terms {
			sel.NodeSelectorTerms = append(sel.NodeSelectorTerms, core.NodeSelectorTerm{MatchExpressions: t})
		}
		return &core.Affinity{NodeAffinity: &core.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: sel}}
	}

	cases := []struct {
		name   string
		shared string
		// sibling, when set, is a second app container's shared request.
		sibling string
		// group is the fronting InstanceType's accelerator group; "-" means no InstanceType.
		group    string
		affinity *core.Affinity
		// runs is how many times the webhook defaults the Pod; zero means once.
		runs    int
		want    *core.Affinity
		wantErr bool
	}{
		{
			name:   "a one-card shared request is not pinned",
			shared: "1", group: group,
			want: nil,
		},
		{
			name:   "a two-card shared request is pinned to nodes with more than one card",
			shared: "2", group: group,
			want: required([]core.NodeSelectorRequirement{pin}),
		},
		{
			// The device plugin allocates each container's tokens on their own, so two containers
			// of two cards each are served by the same two cards.
			name:   "a Pod is pinned to its largest container's card count, not the sum",
			shared: "2", sibling: "2", group: group,
			want: required([]core.NodeSelectorRequirement{pin}),
		},
		{
			name:   "the pin is ANDed into every term the Pod already requires",
			shared: "2", group: group,
			affinity: required([]core.NodeSelectorRequirement{zone}, []core.NodeSelectorRequirement{host}),
			want:     required([]core.NodeSelectorRequirement{zone, pin}, []core.NodeSelectorRequirement{host, pin}),
		},
		{
			name:   "defaulting the Pod again pins it once",
			shared: "2", group: group, runs: 2,
			want: required([]core.NodeSelectorRequirement{pin}),
		},
		{
			name:   "a shared request whose InstanceType cannot be read is rejected",
			shared: "2", group: "-",
			wantErr: true,
		},
		{
			name:   "a shared request whose InstanceType names no accelerator group is rejected",
			shared: "2", group: "",
			wantErr: true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var objs []ctrlcli.Object
			if c.group != "-" {
				it := instanceTypeWithEntrance("")
				it.Spec.AcceleratorGroup = c.group
				objs = append(objs, it)
			}
			w := newPodWebhook(objs...)
			pod := slicedPod(map[core.ResourceName]string{sharedCard: c.shared})
			if c.sibling != "" {
				q := core.ResourceList{sharedCard: resource.MustParse(c.sibling)}
				pod.Spec.Containers = append(pod.Spec.Containers, core.Container{
					Name: "sibling", Resources: core.ResourceRequirements{Requests: q, Limits: q.DeepCopy()},
				})
			}
			pod.Spec.Affinity = c.affinity

			var err error
			for range max(c.runs, 1) {
				if err = w.Default(context.Background(), pod); err != nil {
					break
				}
			}
			if c.wantErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, c.want, pod.Spec.Affinity)
		})
	}
}

func acceleratorTypeWithEntrance(memory string) *workercore.AcceleratorType {
	at := &workercore.AcceleratorType{
		ObjectMeta: meta.ObjectMeta{
			Name:   "at-" + testLocalQueueName,
			Labels: map[string]string{QueueEntranceLabelKey: testLocalQueueName},
		},
		Spec: workercore.AcceleratorTypeSpec{
			AcceleratorGroup: "nvidia-g0",
		},
	}
	at.Status.Detail.Manufacturer = nodefeature.ManufacturerNVIDIA
	at.Status.Detail.Memory = memory
	return at
}

func TestPodWebhook_DefaultFrontedByAcceleratorTypeAndSharedPool(t *testing.T) {
	nvidiaBase := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeExclusive)
	names := logicalResourceNamesForBase(nvidiaBase)
	pnames := partitionResourceNamesForBase(nvidiaBase)
	sharedCard := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeShared)
	profileKey := partitionKey("1g.10gb")

	t.Run("pod routed to LocalQueue fronted only by AcceleratorType folds sliced, partitioned, and pins shared", func(t *testing.T) {
		at := acceleratorTypeWithEntrance("81920Mi")
		at.Status.Detail.SlicedDetail.Physical.Profiles = physicalProfiles()
		w := newPodWebhook(at)

		sliced := slicedPod(map[core.ResourceName]string{names.card: "1", names.memMib: "10240"})
		assert.NoError(t, w.Default(context.Background(), sliced))
		reqSlicedUnits := sliced.Spec.Containers[0].Resources.Requests[names.units]
		assert.Equal(t, int64(200000), reqSlicedUnits.Value())

		part := slicedPod(map[core.ResourceName]string{pnames.card: "1", profileKey: "1"})
		assert.NoError(t, w.Default(context.Background(), part))
		reqPartUnits := part.Spec.Containers[0].Resources.Requests[pnames.units]
		assert.Equal(t, int64(200000), reqPartUnits.Value())

		shared := slicedPod(map[core.ResourceName]string{sharedCard: "2"})
		assert.NoError(t, w.Default(context.Background(), shared))
		if assert.NotNil(t, shared.Spec.Affinity) &&
			assert.NotNil(t, shared.Spec.Affinity.NodeAffinity) &&
			assert.NotNil(t, shared.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution) {
			terms := shared.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
			assert.Equal(t, []core.NodeSelectorTerm{{
				MatchExpressions: []core.NodeSelectorRequirement{{
					Key:      nodefeature.AcceleratableFeatureLabelPrefix + "nvidia-g0.count",
					Operator: core.NodeSelectorOpGt,
					Values:   []string{"1"},
				}},
			}}, terms)
		}
	})

	t.Run("pod routed to LocalQueue fronted by AcceleratorType and multiple InstanceTypes succeeds", func(t *testing.T) {
		at := acceleratorTypeWithEntrance("40960Mi")
		it1 := instanceTypeWithEntrance("40960Mi")
		it1.Name = "derived-it"
		it2 := instanceTypeWithEntrance("40960Mi")
		it2.Name = "custom-it"
		w := newPodWebhook(at, it1, it2)

		pod := slicedPod(map[core.ResourceName]string{names.card: "1", names.memMib: "4096"})
		assert.NoError(t, w.Default(context.Background(), pod))
		reqUnits := pod.Spec.Containers[0].Resources.Requests[names.units]
		assert.Equal(t, int64(160000), reqUnits.Value())

		// Also succeeds when fronted by multiple InstanceTypes without an AcceleratorType.
		wITOnly := newPodWebhook(it1, it2)
		pod2 := slicedPod(map[core.ResourceName]string{names.card: "1", names.memMib: "4096"})
		assert.NoError(t, wITOnly.Default(context.Background(), pod2))
		reqUnits2 := pod2.Spec.Containers[0].Resources.Requests[names.units]
		assert.Equal(t, int64(160000), reqUnits2.Value())
	})

	t.Run("unready AcceleratorType falls back to ready sibling InstanceType on shared LocalQueue", func(t *testing.T) {
		unreadyAT := acceleratorTypeWithEntrance("")
		unreadyAT.Status.Detail = workercore.InstanceTypeDetail{}
		readyIT := instanceTypeWithEntrance("40960Mi")
		readyIT.Name = "ready-sibling-it"
		readyIT.Status.Detail.Manufacturer = nodefeature.ManufacturerNVIDIA

		w := newPodWebhook(unreadyAT, readyIT)
		pod := slicedPod(map[core.ResourceName]string{names.card: "1", names.memMib: "4096"})
		assert.NoError(t, w.Default(context.Background(), pod))
		reqUnits := pod.Spec.Containers[0].Resources.Requests[names.units]
		assert.Equal(t, int64(160000), reqUnits.Value())
	})

	t.Run("cached ready InstanceType avoids APIReader fallback when no AcceleratorType exists", func(t *testing.T) {
		readyIT := instanceTypeWithEntrance("40960Mi")
		readyIT.Status.Detail.Manufacturer = nodefeature.ManufacturerNVIDIA
		cachedOnly := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(readyIT).Build()
		w := &PodWebhook{Client: cachedOnly, APIReader: nil}

		pod := slicedPod(map[core.ResourceName]string{names.card: "1", names.memMib: "4096"})
		assert.NoError(t, w.Default(context.Background(), pod))
		reqUnits := pod.Spec.Containers[0].Resources.Requests[names.units]
		assert.Equal(t, int64(160000), reqUnits.Value())

		emptyCache := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).Build()
		liveReader := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).WithObjects(acceleratorTypeWithEntrance("40960Mi")).Build()
		wFallback := &PodWebhook{Client: emptyCache, APIReader: liveReader}
		podFallback := slicedPod(map[core.ResourceName]string{names.card: "1", names.memMib: "4096"})
		assert.NoError(t, wFallback.Default(context.Background(), podFallback))
		reqFallback := podFallback.Spec.Containers[0].Resources.Requests[names.units]
		assert.Equal(t, int64(160000), reqFallback.Value())
	})

	t.Run("conflicting acceleratorGroup across fronting types on one LocalQueue is rejected", func(t *testing.T) {
		at := acceleratorTypeWithEntrance("40960Mi")
		conflictIT := instanceTypeWithEntrance("40960Mi")
		conflictIT.Name = "mismatched-it"
		conflictIT.Spec.AcceleratorGroup = "nvidia-other"

		w := newPodWebhook(at, conflictIT)
		pod := slicedPod(map[core.ResourceName]string{names.card: "1", names.memMib: "4096"})
		err := w.Default(context.Background(), pod)
		assert.ErrorContains(t, err, "conflicting accelerator groups")
	})
}

func makeContainer(name string, restartPolicy *core.ContainerRestartPolicy, requests map[core.ResourceName]string) core.Container {
	ctr := core.Container{
		Name:          name,
		RestartPolicy: restartPolicy,
	}
	if len(requests) > 0 {
		rl := core.ResourceList{}
		for n, v := range requests {
			rl[n] = resource.MustParse(v)
		}
		ctr.Resources = core.ResourceRequirements{
			Requests: rl,
			Limits:   rl.DeepCopy(),
		}
	}
	return ctr
}

func sequentialInitPod(inits []core.Container, containers ...core.Container) *core.Pod {
	if len(containers) == 0 {
		containers = []core.Container{makeContainer("forge-hold", nil, map[core.ResourceName]string{core.ResourceCPU: "100m"})}
	}
	return &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Namespace: "default",
			Name:      "forge-sandbox",
			Labels:    map[string]string{kueuectrlconst.QueueLabel: testLocalQueueName},
		},
		Spec: core.PodSpec{
			InitContainers: inits,
			Containers:     containers,
		},
	}
}

func TestPodWebhook_SequentialInitContainers(t *testing.T) {
	nvidiaBase := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeExclusive)
	amdBase := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerAMD, workercore.DeviceAllocationModeExclusive)
	nvidiaShared := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeShared)
	snames := logicalResourceNamesForBase(nvidiaBase)
	pnames := partitionResourceNamesForBase(nvidiaBase)
	profile1g := partitionKey("1g.10gb")
	profile2g := partitionKey("2g.20gb")
	always := core.ContainerRestartPolicyAlways

	sentinel := makeContainer("forge-stage-sentinel", nil, map[core.ResourceName]string{core.ResourceCPU: "100m"})

	cases := []struct {
		name           string
		pod            *core.Pod
		runDefault     bool
		wantErr        bool
		wantErrContain string
		wantUnitsKey   core.ResourceName
		wantUnits      int64
	}{
		{
			name: "homogeneous exclusive init containers with intervening cpu init container admitted",
			pod: sequentialInitPod([]core.Container{
				makeContainer("forge-runner", nil, map[core.ResourceName]string{nvidiaBase: "1", core.ResourceCPU: "2"}),
				sentinel,
				makeContainer("forge-verifier", nil, map[core.ResourceName]string{nvidiaBase: "1", core.ResourceCPU: "4"}),
			}),
		},
		{
			name: "homogeneous shared init containers with intervening cpu init container admitted",
			pod: sequentialInitPod([]core.Container{
				makeContainer("forge-runner", nil, map[core.ResourceName]string{nvidiaShared: "1"}),
				sentinel,
				makeContainer("forge-verifier", nil, map[core.ResourceName]string{nvidiaShared: "1"}),
			}),
		},
		{
			name: "homogeneous sliced percentage init containers defaulted and admitted",
			pod: sequentialInitPod([]core.Container{
				makeContainer("forge-runner", nil, map[core.ResourceName]string{
					snames.card: "1", snames.memPct: "60", snames.coresPct: "50",
				}),
				sentinel,
				makeContainer("forge-verifier", nil, map[core.ResourceName]string{
					snames.card: "1", snames.memPct: "60", snames.coresPct: "50",
				}),
			}),
			runDefault:   true,
			wantUnitsKey: snames.units,
			wantUnits:    960000,
		},
		{
			name: "homogeneous sliced memory-mib init containers defaulted and admitted",
			pod: sequentialInitPod([]core.Container{
				makeContainer("forge-runner", nil, map[core.ResourceName]string{
					snames.card: "1", snames.memMib: "10240",
				}),
				sentinel,
				makeContainer("forge-verifier", nil, map[core.ResourceName]string{
					snames.card: "1", snames.memMib: "10240",
				}),
			}),
			runDefault:   true,
			wantUnitsKey: snames.units,
			wantUnits:    200000,
		},
		{
			name: "homogeneous partitioned init containers defaulted and admitted",
			pod: sequentialInitPod([]core.Container{
				makeContainer("forge-runner", nil, map[core.ResourceName]string{
					pnames.card: "1", profile1g: "1",
				}),
				sentinel,
				makeContainer("forge-verifier", nil, map[core.ResourceName]string{
					pnames.card: "1", profile1g: "1",
				}),
			}),
			runDefault:   true,
			wantUnitsKey: pnames.units,
			wantUnits:    200000,
		},
		{
			name: "heterogeneous exclusive card counts rejected",
			pod: sequentialInitPod([]core.Container{
				makeContainer("forge-runner", nil, map[core.ResourceName]string{nvidiaBase: "1"}),
				sentinel,
				makeContainer("forge-verifier", nil, map[core.ResourceName]string{nvidiaBase: "2"}),
			}),
			wantErr:        true,
			wantErrContain: "spec.initContainers[2].resources.limits",
		},
		{
			name: "heterogeneous exclusive accelerator bases rejected",
			pod: sequentialInitPod([]core.Container{
				makeContainer("forge-runner", nil, map[core.ResourceName]string{nvidiaBase: "1"}),
				makeContainer("forge-verifier", nil, map[core.ResourceName]string{amdBase: "1"}),
			}),
			wantErr:        true,
			wantErrContain: "spec.initContainers[1].resources.limits",
		},
		{
			name: "heterogeneous shared card counts rejected",
			pod: sequentialInitPod([]core.Container{
				makeContainer("forge-runner", nil, map[core.ResourceName]string{nvidiaShared: "1"}),
				makeContainer("forge-verifier", nil, map[core.ResourceName]string{nvidiaShared: "2"}),
			}),
			wantErr:        true,
			wantErrContain: "spec.initContainers[1].resources.limits",
		},
		{
			name: "heterogeneous sliced memory percentages rejected",
			pod: sequentialInitPod([]core.Container{
				makeContainer("forge-runner", nil, map[core.ResourceName]string{
					snames.card: "1", snames.memPct: "60", snames.coresPct: "50",
				}),
				makeContainer("forge-verifier", nil, map[core.ResourceName]string{
					snames.card: "1", snames.memPct: "40", snames.coresPct: "50",
				}),
			}),
			runDefault:     true,
			wantErr:        true,
			wantErrContain: "spec.initContainers[1].resources.limits",
		},
		{
			name: "heterogeneous sliced cores percentages rejected",
			pod: sequentialInitPod([]core.Container{
				makeContainer("forge-runner", nil, map[core.ResourceName]string{
					snames.card: "1", snames.memPct: "60", snames.coresPct: "50",
				}),
				makeContainer("forge-verifier", nil, map[core.ResourceName]string{
					snames.card: "1", snames.memPct: "60", snames.coresPct: "80",
				}),
			}),
			runDefault:     true,
			wantErr:        true,
			wantErrContain: "spec.initContainers[1].resources.limits",
		},
		{
			name: "heterogeneous sliced memory key shapes rejected",
			pod: sequentialInitPod([]core.Container{
				makeContainer("forge-runner", nil, map[core.ResourceName]string{
					snames.card: "1", snames.memPct: "50",
				}),
				makeContainer("forge-verifier", nil, map[core.ResourceName]string{
					snames.card: "1", snames.memMib: "40960",
				}),
			}),
			runDefault:     true,
			wantErr:        true,
			wantErrContain: "spec.initContainers[1].resources.limits",
		},
		{
			name: "heterogeneous partitioned profiles rejected",
			pod: sequentialInitPod([]core.Container{
				makeContainer("forge-runner", nil, map[core.ResourceName]string{
					pnames.card: "1", profile1g: "1",
				}),
				makeContainer("forge-verifier", nil, map[core.ResourceName]string{
					pnames.card: "1", profile2g: "1",
				}),
			}),
			runDefault:     true,
			wantErr:        true,
			wantErrContain: "spec.initContainers[1].resources.limits",
		},
		{
			name: "mixed families across sequential init containers rejected",
			pod: sequentialInitPod([]core.Container{
				makeContainer("forge-runner", nil, map[core.ResourceName]string{nvidiaBase: "1"}),
				makeContainer("forge-verifier", nil, map[core.ResourceName]string{nvidiaShared: "1"}),
			}),
			wantErr:        true,
			wantErrContain: "one accelerator family",
		},
		{
			name: "two running sliced containers still rejected by rule 6",
			pod: sequentialInitPod(nil,
				makeContainer("main", nil, map[core.ResourceName]string{snames.card: "1", snames.memPct: "50"}),
				makeContainer("aux", nil, map[core.ResourceName]string{snames.card: "1", snames.memPct: "50"}),
			),
			wantErr:        true,
			wantErrContain: "slicing family",
		},
		{
			name: "two running partitioned containers still rejected by rule 6",
			pod: sequentialInitPod(nil,
				makeContainer("main", nil, map[core.ResourceName]string{pnames.card: "1", profile1g: "1"}),
				makeContainer("aux", nil, map[core.ResourceName]string{pnames.card: "1", profile1g: "1"}),
			),
			wantErr:        true,
			wantErrContain: "slicing family",
		},
		{
			name: "init container plus running container still rejected by rule 1",
			pod: sequentialInitPod(
				[]core.Container{
					makeContainer("forge-runner", nil, map[core.ResourceName]string{snames.card: "1", snames.memPct: "50"}),
					makeContainer("forge-verifier", nil, map[core.ResourceName]string{snames.card: "1", snames.memPct: "50"}),
				},
				makeContainer("main", nil, map[core.ResourceName]string{snames.card: "1", snames.memPct: "50"}),
			),
			wantErr:        true,
			wantErrContain: "spec.initContainers",
		},
		{
			name: "restartable sidecar init container still rejected by rule 7",
			pod: sequentialInitPod([]core.Container{
				makeContainer("forge-runner", nil, map[core.ResourceName]string{snames.card: "1", snames.memPct: "50"}),
				makeContainer("sidecar", &always, map[core.ResourceName]string{snames.card: "1", snames.memPct: "50"}),
			}),
			wantErr:        true,
			wantErrContain: "restartable init container",
		},
	}

	it := instanceTypeWithPhysicalProfiles("81920Mi", physicalProfiles()...)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := newPodWebhook(it)
			pod := c.pod.DeepCopy()
			if c.runDefault {
				assert.NoError(t, w.Default(context.Background(), pod))
			}

			_, err := w.ValidateCreate(context.Background(), pod)
			if c.wantErr {
				assert.Error(t, err)
				if c.wantErrContain != "" {
					assert.ErrorContains(t, err, c.wantErrContain)
				}
				return
			}
			assert.NoError(t, err)
			if c.wantUnitsKey != "" {
				for _, idx := range []int{0, 2} {
					units := pod.Spec.InitContainers[idx].Resources.Requests[c.wantUnitsKey]
					assert.Equal(t, c.wantUnits, units.Value(), "units folded on init container %q", pod.Spec.InitContainers[idx].Name)
				}
			}
		})
	}
}

func TestPodWebhook_DefaultRDMACapabilities(t *testing.T) {
	rdmaExclusive := nodefeature.GetRDMAResourceName(workercore.DeviceAllocationModeExclusive)
	rdmaShared := nodefeature.GetRDMAResourceName(workercore.DeviceAllocationModeShared)
	rdmaPartitioned := nodefeature.GetRDMAResourceName(workercore.DeviceAllocationModePartitioned)
	nvidiaExclusive := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeExclusive)
	always := core.ContainerRestartPolicyAlways

	boolPtr := func(v bool) *bool { return &v }
	rl := func(m map[core.ResourceName]string) core.ResourceList {
		if m == nil {
			return nil
		}
		out := core.ResourceList{}
		for k, v := range m {
			out[k] = resource.MustParse(v)
		}
		return out
	}
	podWithContainers := func(inits, apps []core.Container) *core.Pod {
		return &core.Pod{
			ObjectMeta: meta.ObjectMeta{
				Namespace: "default",
				Name:      "p",
				Labels:    map[string]string{kueuectrlconst.QueueLabel: testLocalQueueName},
			},
			Spec: core.PodSpec{
				InitContainers: inits,
				Containers:     apps,
			},
		}
	}

	cases := []struct {
		name     string
		pod      *core.Pod
		runs     int
		wantInit []*core.SecurityContext
		wantApp  []*core.SecurityContext
	}{
		{
			name: "exclusive RDMA in requests and limits injects IPC_LOCK and SYS_RESOURCE",
			pod: podWithContainers(nil, []core.Container{{
				Name: "main",
				Resources: core.ResourceRequirements{
					Requests: rl(map[core.ResourceName]string{rdmaExclusive: "1"}),
					Limits:   rl(map[core.ResourceName]string{rdmaExclusive: "1"}),
				},
			}}),
			wantApp: []*core.SecurityContext{{
				Capabilities: &core.Capabilities{Add: []core.Capability{"IPC_LOCK", "SYS_RESOURCE"}},
			}},
		},
		{
			name: "shared RDMA in requests only injects capabilities",
			pod: podWithContainers(nil, []core.Container{{
				Name: "main",
				Resources: core.ResourceRequirements{
					Requests: rl(map[core.ResourceName]string{rdmaShared: "1"}),
				},
			}}),
			wantApp: []*core.SecurityContext{{
				Capabilities: &core.Capabilities{Add: []core.Capability{"IPC_LOCK", "SYS_RESOURCE"}},
			}},
		},
		{
			name: "partitioned RDMA in limits only injects capabilities",
			pod: podWithContainers(nil, []core.Container{{
				Name: "main",
				Resources: core.ResourceRequirements{
					Limits: rl(map[core.ResourceName]string{rdmaPartitioned: "1"}),
				},
			}}),
			wantApp: []*core.SecurityContext{{
				Capabilities: &core.Capabilities{Add: []core.Capability{"IPC_LOCK", "SYS_RESOURCE"}},
			}},
		},
		{
			name: "zero request with positive limit still injects capabilities",
			pod: podWithContainers(nil, []core.Container{{
				Name: "main",
				Resources: core.ResourceRequirements{
					Requests: rl(map[core.ResourceName]string{rdmaShared: "0"}),
					Limits:   rl(map[core.ResourceName]string{rdmaShared: "1"}),
				},
			}}),
			wantApp: []*core.SecurityContext{{
				Capabilities: &core.Capabilities{Add: []core.Capability{"IPC_LOCK", "SYS_RESOURCE"}},
			}},
		},
		{
			name: "zero RDMA quantity does not inject capabilities",
			pod: podWithContainers(nil, []core.Container{{
				Name: "main",
				Resources: core.ResourceRequirements{
					Requests: rl(map[core.ResourceName]string{rdmaExclusive: "0", rdmaShared: "0", rdmaPartitioned: "0"}),
					Limits:   rl(map[core.ResourceName]string{rdmaExclusive: "0", rdmaShared: "0", rdmaPartitioned: "0"}),
				},
			}}),
			wantApp: []*core.SecurityContext{nil},
		},
		{
			name: "non-RDMA resources do not inject capabilities",
			pod: podWithContainers(nil, []core.Container{{
				Name: "main",
				Resources: core.ResourceRequirements{
					Requests: rl(map[core.ResourceName]string{
						core.ResourceCPU:               "1",
						nvidiaExclusive:                "1",
						"vpc.amazonaws.com/efa":        "1",
						"device.gpustack.ai/rdma.fake": "1",
					}),
					Limits: rl(map[core.ResourceName]string{
						core.ResourceCPU:               "1",
						nvidiaExclusive:                "1",
						"vpc.amazonaws.com/efa":        "1",
						"device.gpustack.ai/rdma.fake": "1",
					}),
				},
			}}),
			wantApp: []*core.SecurityContext{nil},
		},
		{
			name: "injects across init container, native sidecar, and app container while skipping non-RDMA sibling",
			pod: podWithContainers(
				[]core.Container{
					{
						Name: "init-rdma",
						Resources: core.ResourceRequirements{
							Limits: rl(map[core.ResourceName]string{rdmaExclusive: "1"}),
						},
					},
					{
						Name:          "sidecar-rdma",
						RestartPolicy: &always,
						Resources: core.ResourceRequirements{
							Requests: rl(map[core.ResourceName]string{rdmaShared: "1"}),
						},
					},
				},
				[]core.Container{
					{
						Name: "app-rdma",
						Resources: core.ResourceRequirements{
							Limits: rl(map[core.ResourceName]string{rdmaPartitioned: "1"}),
						},
					},
					{
						Name: "app-cpu",
						Resources: core.ResourceRequirements{
							Requests: rl(map[core.ResourceName]string{core.ResourceCPU: "100m"}),
						},
					},
				},
			),
			wantInit: []*core.SecurityContext{
				{Capabilities: &core.Capabilities{Add: []core.Capability{"IPC_LOCK", "SYS_RESOURCE"}}},
				{Capabilities: &core.Capabilities{Add: []core.Capability{"IPC_LOCK", "SYS_RESOURCE"}}},
			},
			wantApp: []*core.SecurityContext{
				{Capabilities: &core.Capabilities{Add: []core.Capability{"IPC_LOCK", "SYS_RESOURCE"}}},
				nil,
			},
		},
		{
			name: "privileged true skips capability injection",
			pod: podWithContainers(nil, []core.Container{{
				Name: "main",
				Resources: core.ResourceRequirements{
					Limits: rl(map[core.ResourceName]string{rdmaShared: "1"}),
				},
				SecurityContext: &core.SecurityContext{
					Privileged: boolPtr(true),
				},
			}}),
			wantApp: []*core.SecurityContext{{
				Privileged: boolPtr(true),
			}},
		},
		{
			name: "privileged false injects capabilities and preserves allowPrivilegeEscalation",
			pod: podWithContainers(nil, []core.Container{{
				Name: "main",
				Resources: core.ResourceRequirements{
					Limits: rl(map[core.ResourceName]string{rdmaShared: "1"}),
				},
				SecurityContext: &core.SecurityContext{
					Privileged:               boolPtr(false),
					AllowPrivilegeEscalation: boolPtr(false),
				},
			}}),
			wantApp: []*core.SecurityContext{{
				Privileged:               boolPtr(false),
				AllowPrivilegeEscalation: boolPtr(false),
				Capabilities:             &core.Capabilities{Add: []core.Capability{"IPC_LOCK", "SYS_RESOURCE"}},
			}},
		},
		{
			name: "allowPrivilegeEscalation true is preserved without mutating privileged",
			pod: podWithContainers(nil, []core.Container{{
				Name: "main",
				Resources: core.ResourceRequirements{
					Limits: rl(map[core.ResourceName]string{rdmaShared: "1"}),
				},
				SecurityContext: &core.SecurityContext{
					AllowPrivilegeEscalation: boolPtr(true),
				},
			}}),
			wantApp: []*core.SecurityContext{{
				AllowPrivilegeEscalation: boolPtr(true),
				Capabilities:             &core.Capabilities{Add: []core.Capability{"IPC_LOCK", "SYS_RESOURCE"}},
			}},
		},
		{
			name: "drop IPC_LOCK adds only SYS_RESOURCE",
			pod: podWithContainers(nil, []core.Container{{
				Name: "main",
				Resources: core.ResourceRequirements{
					Limits: rl(map[core.ResourceName]string{rdmaShared: "1"}),
				},
				SecurityContext: &core.SecurityContext{
					Capabilities: &core.Capabilities{Drop: []core.Capability{"IPC_LOCK"}},
				},
			}}),
			wantApp: []*core.SecurityContext{{
				Capabilities: &core.Capabilities{
					Add:  []core.Capability{"SYS_RESOURCE"},
					Drop: []core.Capability{"IPC_LOCK"},
				},
			}},
		},
		{
			name: "drop cap_ipc_lock is normalized case-insensitively with CAP_ prefix stripped",
			pod: podWithContainers(nil, []core.Container{{
				Name: "main",
				Resources: core.ResourceRequirements{
					Limits: rl(map[core.ResourceName]string{rdmaShared: "1"}),
				},
				SecurityContext: &core.SecurityContext{
					Capabilities: &core.Capabilities{Drop: []core.Capability{"cap_ipc_lock"}},
				},
			}}),
			wantApp: []*core.SecurityContext{{
				Capabilities: &core.Capabilities{
					Add:  []core.Capability{"SYS_RESOURCE"},
					Drop: []core.Capability{"cap_ipc_lock"},
				},
			}},
		},
		{
			name: "drop SYS_RESOURCE adds only IPC_LOCK",
			pod: podWithContainers(nil, []core.Container{{
				Name: "main",
				Resources: core.ResourceRequirements{
					Limits: rl(map[core.ResourceName]string{rdmaShared: "1"}),
				},
				SecurityContext: &core.SecurityContext{
					Capabilities: &core.Capabilities{Drop: []core.Capability{"SYS_RESOURCE"}},
				},
			}}),
			wantApp: []*core.SecurityContext{{
				Capabilities: &core.Capabilities{
					Add:  []core.Capability{"IPC_LOCK"},
					Drop: []core.Capability{"SYS_RESOURCE"},
				},
			}},
		},
		{
			name: "drop CAP_SYS_RESOURCE adds only IPC_LOCK",
			pod: podWithContainers(nil, []core.Container{{
				Name: "main",
				Resources: core.ResourceRequirements{
					Limits: rl(map[core.ResourceName]string{rdmaShared: "1"}),
				},
				SecurityContext: &core.SecurityContext{
					Capabilities: &core.Capabilities{Drop: []core.Capability{"CAP_SYS_RESOURCE"}},
				},
			}}),
			wantApp: []*core.SecurityContext{{
				Capabilities: &core.Capabilities{
					Add:  []core.Capability{"IPC_LOCK"},
					Drop: []core.Capability{"CAP_SYS_RESOURCE"},
				},
			}},
		},
		{
			name: "drop ALL skips both capabilities",
			pod: podWithContainers(nil, []core.Container{{
				Name: "main",
				Resources: core.ResourceRequirements{
					Limits: rl(map[core.ResourceName]string{rdmaShared: "1"}),
				},
				SecurityContext: &core.SecurityContext{
					Capabilities: &core.Capabilities{Drop: []core.Capability{"ALL"}},
				},
			}}),
			wantApp: []*core.SecurityContext{{
				Capabilities: &core.Capabilities{Drop: []core.Capability{"ALL"}},
			}},
		},
		{
			name: "drop cap_all skips both capabilities",
			pod: podWithContainers(nil, []core.Container{{
				Name: "main",
				Resources: core.ResourceRequirements{
					Limits: rl(map[core.ResourceName]string{rdmaShared: "1"}),
				},
				SecurityContext: &core.SecurityContext{
					Capabilities: &core.Capabilities{Drop: []core.Capability{"cap_all"}},
				},
			}}),
			wantApp: []*core.SecurityContext{{
				Capabilities: &core.Capabilities{Drop: []core.Capability{"cap_all"}},
			}},
		},
		{
			name: "existing Add CAP_IPC_LOCK deduplicates and appends only SYS_RESOURCE",
			pod: podWithContainers(nil, []core.Container{{
				Name: "main",
				Resources: core.ResourceRequirements{
					Limits: rl(map[core.ResourceName]string{rdmaShared: "1"}),
				},
				SecurityContext: &core.SecurityContext{
					Capabilities: &core.Capabilities{Add: []core.Capability{"CAP_IPC_LOCK"}},
				},
			}}),
			wantApp: []*core.SecurityContext{{
				Capabilities: &core.Capabilities{Add: []core.Capability{"CAP_IPC_LOCK", "SYS_RESOURCE"}},
			}},
		},
		{
			name: "existing Add ipc_lock deduplicates and preserves other capabilities",
			pod: podWithContainers(nil, []core.Container{{
				Name: "main",
				Resources: core.ResourceRequirements{
					Limits: rl(map[core.ResourceName]string{rdmaShared: "1"}),
				},
				SecurityContext: &core.SecurityContext{
					Capabilities: &core.Capabilities{Add: []core.Capability{"NET_BIND_SERVICE", "ipc_lock"}},
				},
			}}),
			wantApp: []*core.SecurityContext{{
				Capabilities: &core.Capabilities{Add: []core.Capability{"NET_BIND_SERVICE", "ipc_lock", "SYS_RESOURCE"}},
			}},
		},
		{
			name: "defaulting twice is idempotent",
			pod: podWithContainers(nil, []core.Container{{
				Name: "main",
				Resources: core.ResourceRequirements{
					Limits: rl(map[core.ResourceName]string{rdmaShared: "1"}),
				},
			}}),
			runs: 2,
			wantApp: []*core.SecurityContext{{
				Capabilities: &core.Capabilities{Add: []core.Capability{"IPC_LOCK", "SYS_RESOURCE"}},
			}},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := &PodWebhook{}
			pod := c.pod.DeepCopy()
			for range max(c.runs, 1) {
				assert.NoError(t, w.Default(context.Background(), pod))
			}
			for i, want := range c.wantInit {
				assert.Equal(t, want, pod.Spec.InitContainers[i].SecurityContext, "init container %d", i)
			}
			for i, want := range c.wantApp {
				assert.Equal(t, want, pod.Spec.Containers[i].SecurityContext, "app container %d", i)
			}
		})
	}
}

func TestPodWebhook_DefaultSharedRDMAPinsCount(t *testing.T) {
	rdmaExclusive := nodefeature.GetRDMAResourceName(workercore.DeviceAllocationModeExclusive)
	rdmaShared := nodefeature.GetRDMAResourceName(workercore.DeviceAllocationModeShared)
	rdmaPartitioned := nodefeature.GetRDMAResourceName(workercore.DeviceAllocationModePartitioned)
	sharedCard := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeShared)
	always := core.ContainerRestartPolicyAlways

	rdmaPin := func(gt string) core.NodeSelectorRequirement {
		return core.NodeSelectorRequirement{
			Key:      nodefeature.NodeRDMACountLabelKey,
			Operator: core.NodeSelectorOpGt,
			Values:   []string{gt},
		}
	}
	zone := core.NodeSelectorRequirement{Key: core.LabelTopologyZone, Operator: core.NodeSelectorOpIn, Values: []string{"a"}}
	host := core.NodeSelectorRequirement{Key: core.LabelHostname, Operator: core.NodeSelectorOpNotIn, Values: []string{"h"}}

	required := func(terms ...[]core.NodeSelectorRequirement) *core.Affinity {
		sel := &core.NodeSelector{}
		for _, term := range terms {
			sel.NodeSelectorTerms = append(sel.NodeSelectorTerms, core.NodeSelectorTerm{MatchExpressions: term})
		}
		return &core.Affinity{NodeAffinity: &core.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: sel}}
	}
	rl := func(m map[core.ResourceName]string) core.ResourceList {
		if m == nil {
			return nil
		}
		out := core.ResourceList{}
		for k, v := range m {
			out[k] = resource.MustParse(v)
		}
		return out
	}

	cases := []struct {
		name     string
		inits    []core.Container
		apps     []core.Container
		affinity *core.Affinity
		runs     int
		want     *core.Affinity
	}{
		{
			name: "zero shared RDMA is not pinned",
			apps: []core.Container{{
				Name: "main",
				Resources: core.ResourceRequirements{
					Requests: rl(map[core.ResourceName]string{rdmaShared: "0"}),
					Limits:   rl(map[core.ResourceName]string{rdmaShared: "0"}),
				},
			}},
			want: nil,
		},
		{
			name: "one shared RDMA is not pinned",
			apps: []core.Container{{
				Name: "main",
				Resources: core.ResourceRequirements{
					Requests: rl(map[core.ResourceName]string{rdmaShared: "1"}),
					Limits:   rl(map[core.ResourceName]string{rdmaShared: "1"}),
				},
			}},
			want: nil,
		},
		{
			name: "two shared RDMA pins rdma.count > 1 on CPU-only queue without API calls",
			apps: []core.Container{{
				Name: "main",
				Resources: core.ResourceRequirements{
					Requests: rl(map[core.ResourceName]string{rdmaShared: "2"}),
					Limits:   rl(map[core.ResourceName]string{rdmaShared: "2"}),
				},
			}},
			want: required([]core.NodeSelectorRequirement{rdmaPin("1")}),
		},
		{
			name: "four shared RDMA pins rdma.count > 3",
			apps: []core.Container{{
				Name: "main",
				Resources: core.ResourceRequirements{
					Requests: rl(map[core.ResourceName]string{rdmaShared: "4"}),
					Limits:   rl(map[core.ResourceName]string{rdmaShared: "4"}),
				},
			}},
			want: required([]core.NodeSelectorRequirement{rdmaPin("3")}),
		},
		{
			name: "exclusive and partitioned RDMA >= 2 are not pinned",
			apps: []core.Container{
				{
					Name: "excl",
					Resources: core.ResourceRequirements{
						Requests: rl(map[core.ResourceName]string{rdmaExclusive: "4"}),
						Limits:   rl(map[core.ResourceName]string{rdmaExclusive: "4"}),
					},
				},
				{
					Name: "part",
					Resources: core.ResourceRequirements{
						Requests: rl(map[core.ResourceName]string{rdmaPartitioned: "4"}),
						Limits:   rl(map[core.ResourceName]string{rdmaPartitioned: "4"}),
					},
				},
			},
			want: nil,
		},
		{
			name: "pins max across init, native sidecar, and app containers rather than sum",
			inits: []core.Container{
				{
					Name: "init",
					Resources: core.ResourceRequirements{
						Requests: rl(map[core.ResourceName]string{rdmaShared: "2"}),
					},
				},
				{
					Name:          "sidecar",
					RestartPolicy: &always,
					Resources: core.ResourceRequirements{
						Limits: rl(map[core.ResourceName]string{rdmaShared: "4"}),
					},
				},
			},
			apps: []core.Container{
				{
					Name: "main",
					Resources: core.ResourceRequirements{
						Requests: rl(map[core.ResourceName]string{rdmaShared: "3"}),
					},
				},
			},
			want: required([]core.NodeSelectorRequirement{rdmaPin("3")}),
		},
		{
			name: "checks both Requests and Limits when Requests is zero and Limits is positive",
			apps: []core.Container{{
				Name: "main",
				Resources: core.ResourceRequirements{
					Requests: rl(map[core.ResourceName]string{rdmaShared: "0"}),
					Limits:   rl(map[core.ResourceName]string{rdmaShared: "3"}),
				},
			}},
			want: required([]core.NodeSelectorRequirement{rdmaPin("2")}),
		},
		{
			name: "empty NodeAffinity gets a new NodeSelectorTerm with the pin",
			apps: []core.Container{{
				Name: "main",
				Resources: core.ResourceRequirements{
					Limits: rl(map[core.ResourceName]string{rdmaShared: "2"}),
				},
			}},
			affinity: &core.Affinity{NodeAffinity: &core.NodeAffinity{}},
			want:     required([]core.NodeSelectorRequirement{rdmaPin("1")}),
		},
		{
			name: "pin is appended to every existing NodeSelectorTerm",
			apps: []core.Container{{
				Name: "main",
				Resources: core.ResourceRequirements{
					Limits: rl(map[core.ResourceName]string{rdmaShared: "2"}),
				},
			}},
			affinity: required([]core.NodeSelectorRequirement{zone}, []core.NodeSelectorRequirement{host}),
			want:     required([]core.NodeSelectorRequirement{zone, rdmaPin("1")}, []core.NodeSelectorRequirement{host, rdmaPin("1")}),
		},
		{
			name: "defaulting twice deduplicates the pin idempotently",
			apps: []core.Container{{
				Name: "main",
				Resources: core.ResourceRequirements{
					Limits: rl(map[core.ResourceName]string{rdmaShared: "2"}),
				},
			}},
			runs: 2,
			want: required([]core.NodeSelectorRequirement{rdmaPin("1")}),
		},
		{
			name: "pre-existing identical rdma.count pin is not duplicated",
			apps: []core.Container{{
				Name: "main",
				Resources: core.ResourceRequirements{
					Limits: rl(map[core.ResourceName]string{rdmaShared: "2"}),
				},
			}},
			affinity: required([]core.NodeSelectorRequirement{zone, rdmaPin("1")}),
			want:     required([]core.NodeSelectorRequirement{zone, rdmaPin("1")}),
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// Nil Client and APIReader guarantees pinSharedRDMACount performs zero API calls.
			w := &PodWebhook{}
			pod := &core.Pod{
				ObjectMeta: meta.ObjectMeta{
					Namespace: "default",
					Name:      "p",
					Labels:    map[string]string{kueuectrlconst.QueueLabel: "cpu-only-lq"},
				},
				Spec: core.PodSpec{
					InitContainers: c.inits,
					Containers:     c.apps,
					Affinity:       c.affinity.DeepCopy(),
				},
			}
			for range max(c.runs, 1) {
				assert.NoError(t, w.Default(context.Background(), pod))
			}
			assert.Equal(t, c.want, pod.Spec.Affinity)
		})
	}

	t.Run("shared GPU and shared RDMA >= 2 both pin onto every term", func(t *testing.T) {
		it := instanceTypeWithEntrance("")
		it.Spec.AcceleratorGroup = "nvidia-g0"
		w := newPodWebhook(it)
		pod := slicedPod(map[core.ResourceName]string{
			sharedCard: "2",
			rdmaShared: "4",
		})
		pod.Spec.Affinity = required([]core.NodeSelectorRequirement{zone})

		assert.NoError(t, w.Default(context.Background(), pod))
		gpuPin := core.NodeSelectorRequirement{
			Key:      nodefeature.AcceleratableFeatureLabelPrefix + "nvidia-g0.count",
			Operator: core.NodeSelectorOpGt,
			Values:   []string{"1"},
		}
		assert.Equal(t, required([]core.NodeSelectorRequirement{zone, gpuPin, rdmaPin("3")}), pod.Spec.Affinity)
	})
}

func TestPodWebhook_ExternalAllocatorMode(t *testing.T) {
	nvidiaBase := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeExclusive)
	nvidiaShared := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeShared)
	names := logicalResourceNamesForBase(nvidiaBase)
	pnames := partitionResourceNamesForBase(nvidiaBase)
	profileKey := partitionKey("1g.10gb")

	externalIT := func() *workercore.InstanceType {
		it := instanceTypeWithEntrance("81920Mi")
		it.Spec.AcceleratorGroup = "nvidia-h100"
		it.Status.Detail.Manufacturer = nodefeature.ManufacturerNVIDIA
		it.Status.Detail.AllocatorMode = workercore.DeviceAllocatorModeExternal
		return it
	}
	externalAT := func() *workercore.AcceleratorType {
		return &workercore.AcceleratorType{
			ObjectMeta: meta.ObjectMeta{
				Name:   "at-" + testLocalQueueName,
				Labels: map[string]string{QueueEntranceLabelKey: testLocalQueueName},
			},
			Spec: workercore.AcceleratorTypeSpec{
				AcceleratorGroup: "nvidia-h100",
			},
			Status: workercore.AcceleratorTypeStatus{
				Detail: workercore.InstanceTypeDetail{
					Manufacturer: nodefeature.ManufacturerNVIDIA,
					InstanceTypeAcceleratorDetail: workercore.InstanceTypeAcceleratorDetail{
						Memory:        "81920Mi",
						AllocatorMode: workercore.DeviceAllocatorModeExternal,
					},
				},
			},
		}
	}
	managedIT := func() *workercore.InstanceType {
		it := instanceTypeWithPhysicalProfiles("81920Mi", physicalProfiles()...)
		it.Spec.AcceleratorGroup = "nvidia-h100"
		it.Status.Detail.AllocatorMode = workercore.DeviceAllocatorModeManaged
		return it
	}
	notReadyIT := func() *workercore.InstanceType {
		it := instanceTypeWithEntrance("")
		it.Spec.AcceleratorGroup = "nvidia-h100"
		return it
	}

	cases := []struct {
		name          string
		pool          ctrlcli.Object
		pod           *core.Pod
		runDefault    bool
		wantErr       bool
		wantRetryable bool
		wantSubstr    string
	}{
		{
			name:       "shared: 1 rejected on External InstanceType",
			pool:       externalIT(),
			pod:        slicedPod(map[core.ResourceName]string{nvidiaShared: "1"}),
			runDefault: true,
			wantErr:    true,
			wantSubstr: "deviceManager.allocator.accelerator.enabled=true",
		},
		{
			name:       "shared: 2 rejected on External InstanceType",
			pool:       externalIT(),
			pod:        slicedPod(map[core.ResourceName]string{nvidiaShared: "2"}),
			runDefault: true,
			wantErr:    true,
			wantSubstr: "allocatorMode=External",
		},
		{
			name:       "sliced memory-percentage rejected on External AcceleratorType",
			pool:       externalAT(),
			pod:        slicedPod(map[core.ResourceName]string{names.card: "1", names.memPct: "50"}),
			runDefault: true,
			wantErr:    true,
			wantSubstr: "deviceManager.allocator.accelerator.enabled=true",
		},
		{
			name:       "sliced memory-mib rejected on External InstanceType",
			pool:       externalIT(),
			pod:        slicedPod(map[core.ResourceName]string{names.card: "1", names.memMib: "10240"}),
			runDefault: true,
			wantErr:    true,
			wantSubstr: "allocatorMode=External",
		},
		{
			name:       "sliced units rejected on External InstanceType",
			pool:       externalIT(),
			pod:        slicedPod(map[core.ResourceName]string{names.card: "1", names.memPct: "25", names.units: "400000"}),
			wantErr:    true,
			wantSubstr: "allocatorMode=External",
		},
		{
			name:       "partitioned rejected on External InstanceType (ValidateCreate)",
			pool:       externalIT(),
			pod:        slicedPod(map[core.ResourceName]string{pnames.card: "1", profileKey: "1"}),
			wantErr:    true,
			wantSubstr: "deviceManager.allocator.accelerator.enabled=true",
		},
		{
			name:       "partitioned rejected with actionable message on External InstanceType (Default)",
			pool:       externalIT(),
			pod:        slicedPod(map[core.ResourceName]string{pnames.card: "1", profileKey: "1"}),
			runDefault: true,
			wantErr:    true,
			wantSubstr: "deviceManager.allocator.accelerator.enabled=true",
		},
		{
			name:       "initContainer shared: 1 rejected on External pool",
			pool:       externalIT(),
			pod:        initContainerPod(map[core.ResourceName]string{nvidiaShared: "1"}),
			wantErr:    true,
			wantSubstr: "allocatorMode=External",
		},
		{
			name:          "non-exclusive request returns retryable error when pool detail is not ready",
			pool:          notReadyIT(),
			pod:           slicedPod(map[core.ResourceName]string{nvidiaShared: "1"}),
			wantErr:       true,
			wantRetryable: true,
			wantSubstr:    "not ready yet",
		},
		{
			name:       "non-exclusive shared: 1 allowed on Managed pool",
			pool:       managedIT(),
			pod:        slicedPod(map[core.ResourceName]string{nvidiaShared: "1"}),
			runDefault: true,
		},
		{
			name:       "non-exclusive sliced allowed on Managed pool",
			pool:       managedIT(),
			pod:        slicedPod(map[core.ResourceName]string{names.card: "1", names.memPct: "50"}),
			runDefault: true,
		},
		{
			name:       "whole-card exclusive allowed on External pool",
			pool:       externalIT(),
			pod:        slicedPod(map[core.ResourceName]string{nvidiaBase: "2"}),
			runDefault: true,
		},
		{
			name: "whole-card exclusive allowed even when pool detail is not ready",
			pool: notReadyIT(),
			pod:  slicedPod(map[core.ResourceName]string{nvidiaBase: "1"}),
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := newPodWebhook(c.pool)
			pod := c.pod.DeepCopy()
			var err error
			if c.runDefault {
				err = w.Default(context.Background(), pod)
			}
			if err == nil {
				_, err = w.ValidateCreate(context.Background(), pod)
			}
			if !c.wantErr {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			if c.wantRetryable {
				assert.True(t, kerrors.IsInternalError(err), "expected retryable InternalError, got %v", err)
			}
			if c.wantSubstr != "" {
				assert.Contains(t, err.Error(), c.wantSubstr)
			}
		})
	}
}

func TestPodWebhook_ExternalShared(t *testing.T) {
	nvidiaBase := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeExclusive)
	nvidiaShared := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeShared)
	metaxBase := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerMetaX, workercore.DeviceAllocationModeExclusive)
	metaxShared := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerMetaX, workercore.DeviceAllocationModeShared)
	metaxCustomShared := core.ResourceName("metax-tech.com/shared-gpu")

	mkExternalIT := func(mfr, group, exCap, shCap string) *workercore.InstanceType {
		it := instanceTypeWithEntrance("81920Mi")
		it.Spec.AcceleratorGroup = group
		it.Status.Detail.Manufacturer = mfr
		it.Status.Detail.AllocatorMode = workercore.DeviceAllocatorModeExternal
		if exCap != "" {
			it.Status.Accelerator.Capacity = resource.MustParse(exCap)
		}
		if shCap != "" {
			it.Status.AcceleratorShared.Capacity = resource.MustParse(shCap)
		}
		return it
	}
	mkManagedIT := func(mfr, group string) *workercore.InstanceType {
		it := instanceTypeWithEntrance("81920Mi")
		it.Spec.AcceleratorGroup = group
		it.Status.Detail.Manufacturer = mfr
		it.Status.Detail.AllocatorMode = workercore.DeviceAllocatorModeManaged
		it.Status.Accelerator.Capacity = resource.MustParse("8")
		it.Status.AcceleratorShared.Capacity = resource.MustParse("80")
		return it
	}

	t.Run("Pattern A custom sharedRes translates standalone Pod, skips pinSharedCardCount, and enforces 8 normative rules", func(t *testing.T) {
		restore := nodefeature.ApplyExternalSharedConfigForTest(map[string]nodefeature.ExternalSharedConfig{
			nodefeature.ManufacturerMetaX: {
				Enabled:      true,
				ResourceName: metaxCustomShared,
			},
		})
		defer restore()

		extSharedPool := mkExternalIT(nodefeature.ManufacturerMetaX, "metax-c500", "8", "80")
		extSharedOnlyPool := mkExternalIT(nodefeature.ManufacturerMetaX, "metax-c500", "0", "80")
		extExclusiveOnlyPool := mkExternalIT(nodefeature.ManufacturerMetaX, "metax-c500", "8", "0")
		managedPool := mkManagedIT(nodefeature.ManufacturerMetaX, "metax-c500")

		t.Run("standalone Pod <base>.shared translates to custom sharedRes and skips .count pin on External Shared pool", func(t *testing.T) {
			w := newPodWebhook(extSharedPool)
			pod := slicedPod(map[core.ResourceName]string{metaxShared: "2"})
			require.NoError(t, w.Default(context.Background(), pod))

			assert.Equal(t, resource.MustParse("2"), pod.Spec.Containers[0].Resources.Requests[metaxCustomShared])
			assert.Equal(t, resource.MustParse("2"), pod.Spec.Containers[0].Resources.Limits[metaxCustomShared])
			_, hasOldReq := pod.Spec.Containers[0].Resources.Requests[metaxShared]
			_, hasOldLim := pod.Spec.Containers[0].Resources.Limits[metaxShared]
			assert.False(t, hasOldReq, "expected <base>.shared removed from Requests")
			assert.False(t, hasOldLim, "expected <base>.shared removed from Limits")
			assert.Nil(t, pod.Spec.Affinity, "expected pinSharedCardCount skipped on External Shared pool")

			_, err := w.ValidateCreate(context.Background(), pod)
			require.NoError(t, err)
		})

		t.Run("Pod already requesting custom sharedRes directly stays intact and is admitted", func(t *testing.T) {
			w := newPodWebhook(extSharedPool)
			pod := slicedPod(map[core.ResourceName]string{metaxCustomShared: "3"})
			require.NoError(t, w.Default(context.Background(), pod))

			assert.Equal(t, resource.MustParse("3"), pod.Spec.Containers[0].Resources.Requests[metaxCustomShared])
			assert.Equal(t, resource.MustParse("3"), pod.Spec.Containers[0].Resources.Limits[metaxCustomShared])
			assert.Nil(t, pod.Spec.Affinity)

			_, err := w.ValidateCreate(context.Background(), pod)
			require.NoError(t, err)
		})

		t.Run("Managed pool does NOT rewrite <base>.shared and still pins .count", func(t *testing.T) {
			w := newPodWebhook(managedPool)
			pod := slicedPod(map[core.ResourceName]string{metaxShared: "2"})
			require.NoError(t, w.Default(context.Background(), pod))

			assert.Equal(t, resource.MustParse("2"), pod.Spec.Containers[0].Resources.Requests[metaxShared])
			_, hasCustom := pod.Spec.Containers[0].Resources.Requests[metaxCustomShared]
			assert.False(t, hasCustom, "Managed pool must not rewrite <base>.shared")
			require.NotNil(t, pod.Spec.Affinity, "Managed pool must still pin .count for shared >= 2")

			_, err := w.ValidateCreate(context.Background(), pod)
			require.NoError(t, err)
		})

		t.Run("whole-card exclusive rejected on External Shared-only pool (EX=0, SH>0)", func(t *testing.T) {
			w := newPodWebhook(extSharedOnlyPool)
			pod := slicedPod(map[core.ResourceName]string{metaxBase: "1"})
			require.NoError(t, w.Default(context.Background(), pod))
			_, err := w.ValidateCreate(context.Background(), pod)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "shared-only")
		})

		t.Run("custom sharedRes admitted for queueing during transient SH=0 when external.shared.enabled=true", func(t *testing.T) {
			w := newPodWebhook(extExclusiveOnlyPool)
			pod := slicedPod(map[core.ResourceName]string{metaxCustomShared: "1"})
			_, err := w.ValidateCreate(context.Background(), pod)
			require.NoError(t, err)
		})

		t.Run("shared request rejected on External Exclusive-only pool when external.shared.enabled=false", func(t *testing.T) {
			w := newPodWebhook(mkExternalIT(nodefeature.ManufacturerNVIDIA, "nvidia-h100", "8", "0"))
			pod := slicedPod(map[core.ResourceName]string{nvidiaShared: "1"})
			_, err := w.ValidateCreate(context.Background(), pod)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "allocator.enabled=true")
		})

		t.Run("Mixed pool does NOT rewrite <base>.shared to custom sharedRes", func(t *testing.T) {
			mixedPool := mkExternalIT(nodefeature.ManufacturerMetaX, "metax-c500", "8", "80")
			mixedPool.Status.Detail.AllocatorMode = workercore.DeviceAllocatorModeMixed
			w := newPodWebhook(mixedPool)
			pod := slicedPod(map[core.ResourceName]string{metaxShared: "2"})
			require.NoError(t, w.Default(context.Background(), pod))

			assert.Equal(t, resource.MustParse("2"), pod.Spec.Containers[0].Resources.Requests[metaxShared])
			assert.Equal(t, resource.MustParse("2"), pod.Spec.Containers[0].Resources.Limits[metaxShared])
			_, hasCustom := pod.Spec.Containers[0].Resources.Requests[metaxCustomShared]
			assert.False(t, hasCustom, "Mixed pool must not rewrite <base>.shared to custom sharedRes")
		})

		t.Run("normative rule 1: mixing custom sharedRes and exclusive in one Pod is rejected", func(t *testing.T) {
			w := newPodWebhook(extSharedPool)
			pod := slicedPod(map[core.ResourceName]string{metaxCustomShared: "1", metaxBase: "1"})
			_, err := w.ValidateCreate(context.Background(), pod)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "only one accelerator family")
		})

		t.Run("normative rule 7: native sidecar requesting custom sharedRes is rejected", func(t *testing.T) {
			w := newPodWebhook(extSharedPool)
			always := core.ContainerRestartPolicyAlways
			pod := &core.Pod{
				ObjectMeta: meta.ObjectMeta{
					Name:   "sidecar-custom-shared",
					Labels: map[string]string{kueuectrlconst.QueueLabel: testLocalQueueName},
				},
				Spec: core.PodSpec{
					InitContainers: []core.Container{{
						Name:          "sidecar",
						RestartPolicy: &always,
						Resources: core.ResourceRequirements{
							Limits: core.ResourceList{metaxCustomShared: resource.MustParse("1")},
						},
					}},
					Containers: []core.Container{{Name: "main"}},
				},
			}
			_, err := w.ValidateCreate(context.Background(), pod)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "native sidecar")
		})

		t.Run("normative rule 8: heterogeneous initContainers with custom sharedRes rejected", func(t *testing.T) {
			w := newPodWebhook(extSharedPool)
			pod := &core.Pod{
				ObjectMeta: meta.ObjectMeta{
					Name:   "het-init-custom-shared",
					Labels: map[string]string{kueuectrlconst.QueueLabel: testLocalQueueName},
				},
				Spec: core.PodSpec{
					InitContainers: []core.Container{
						{
							Name: "init-1",
							Resources: core.ResourceRequirements{
								Limits: core.ResourceList{metaxCustomShared: resource.MustParse("1")},
							},
						},
						{
							Name: "init-2",
							Resources: core.ResourceRequirements{
								Limits: core.ResourceList{metaxCustomShared: resource.MustParse("2")},
							},
						},
					},
					Containers: []core.Container{{Name: "main"}},
				},
			}
			_, err := w.ValidateCreate(context.Background(), pod)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "identical accelerator requests")
		})
	})

	t.Run("Pattern B base resource translates standalone <base>.shared -> <base> and skips pinSharedCardCount", func(t *testing.T) {
		restore := nodefeature.ApplyExternalSharedConfigForTest(map[string]nodefeature.ExternalSharedConfig{
			nodefeature.ManufacturerNVIDIA: {
				Enabled:      true,
				ResourceName: "",
			},
		})
		defer restore()

		extSharedOnlyPool := mkExternalIT(nodefeature.ManufacturerNVIDIA, "nvidia-h100", "0", "80")

		t.Run("standalone Pod <base>.shared translates to <base> and is admitted on Pattern B pool", func(t *testing.T) {
			w := newPodWebhook(extSharedOnlyPool)
			pod := slicedPod(map[core.ResourceName]string{nvidiaShared: "2"})
			require.NoError(t, w.Default(context.Background(), pod))

			assert.Equal(t, resource.MustParse("2"), pod.Spec.Containers[0].Resources.Requests[nvidiaBase])
			assert.Equal(t, resource.MustParse("2"), pod.Spec.Containers[0].Resources.Limits[nvidiaBase])
			_, hasOld := pod.Spec.Containers[0].Resources.Requests[nvidiaShared]
			assert.False(t, hasOld)
			assert.Nil(t, pod.Spec.Affinity, "expected pinSharedCardCount skipped on External Shared pool")

			_, err := w.ValidateCreate(context.Background(), pod)
			require.NoError(t, err)
		})

		t.Run("Pod directly requesting Pattern B <base> is classified as Shared and admitted on SH>0 pool", func(t *testing.T) {
			w := newPodWebhook(extSharedOnlyPool)
			pod := slicedPod(map[core.ResourceName]string{nvidiaBase: "4"})
			require.NoError(t, w.Default(context.Background(), pod))
			assert.Equal(t, resource.MustParse("4"), pod.Spec.Containers[0].Resources.Requests[nvidiaBase])
			assert.Nil(t, pod.Spec.Affinity)

			_, err := w.ValidateCreate(context.Background(), pod)
			require.NoError(t, err)
		})
	})

	t.Run("externalAllocatorModeRejectionMessage references allocator.enabled", func(t *testing.T) {
		msg := externalAllocatorModeRejectionMessage("instance type", "it-ext", "logical slicing")
		assert.Contains(t, msg, "global.manufacturers.<mfr>.allocator.enabled=true")
	})

	t.Run("translateExternalSharedResources keeps Requests and Limits aligned when target already appears in either list", func(t *testing.T) {
		restore := nodefeature.ApplyExternalSharedConfigForTest(map[string]nodefeature.ExternalSharedConfig{
			nodefeature.ManufacturerMetaX: {
				Enabled:      true,
				ResourceName: metaxCustomShared,
			},
		})
		defer restore()

		extSharedPool := mkExternalIT(nodefeature.ManufacturerMetaX, "metax-c500", "8", "80")
		w := newPodWebhook(extSharedPool)
		pod := &core.Pod{
			ObjectMeta: meta.ObjectMeta{
				Name:   "mixed-req-lim",
				Labels: map[string]string{kueuectrlconst.QueueLabel: testLocalQueueName},
			},
			Spec: core.PodSpec{
				Containers: []core.Container{{
					Name: "main",
					Resources: core.ResourceRequirements{
						Requests: core.ResourceList{metaxCustomShared: resource.MustParse("2")},
						Limits:   core.ResourceList{metaxShared: resource.MustParse("2")},
					},
				}},
			},
		}
		require.NoError(t, w.Default(context.Background(), pod))
		// Neither list should be partially rewritten when the target is already present on the container.
		assert.Contains(t, pod.Spec.Containers[0].Resources.Requests, metaxCustomShared)
		assert.Contains(t, pod.Spec.Containers[0].Resources.Limits, metaxShared)
		assert.NotContains(t, pod.Spec.Containers[0].Resources.Limits, metaxCustomShared)
	})

	t.Run("pinSharedCardCount skips rolling Mixed pool when external sharing is enabled and keeps pin when disabled", func(t *testing.T) {
		mkMixedIT := func(mfr, aKey string) *workercore.InstanceType {
			it := mkExternalIT(mfr, aKey, "8", "80")
			it.Status.Detail.AllocatorMode = workercore.DeviceAllocatorModeMixed
			return it
		}

		t.Run("Mixed pool with external sharing enabled skips distinct-card pin", func(t *testing.T) {
			restore := nodefeature.ApplyExternalSharedConfigForTest(map[string]nodefeature.ExternalSharedConfig{
				nodefeature.ManufacturerNVIDIA: {
					Enabled:      true,
					ResourceName: nvidiaShared,
				},
			})
			defer restore()

			w := newPodWebhook(mkMixedIT(nodefeature.ManufacturerNVIDIA, "nvidia-h100"))
			pod := slicedPod(map[core.ResourceName]string{nvidiaShared: "2"})
			require.NoError(t, w.Default(context.Background(), pod))
			assert.Nil(t, pod.Spec.Affinity)
		})

		t.Run("Mixed pool with custom Pattern A external sharing keeps distinct-card pin on unrewritten <base>.shared", func(t *testing.T) {
			restore := nodefeature.ApplyExternalSharedConfigForTest(map[string]nodefeature.ExternalSharedConfig{
				nodefeature.ManufacturerMetaX: {
					Enabled:      true,
					ResourceName: metaxCustomShared,
				},
			})
			defer restore()

			w := newPodWebhook(mkMixedIT(nodefeature.ManufacturerMetaX, "metax-c500"))
			pod := slicedPod(map[core.ResourceName]string{metaxShared: "2"})
			require.NoError(t, w.Default(context.Background(), pod))
			require.NotNil(t, pod.Spec.Affinity)
			terms := pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
			require.Len(t, terms, 1)
			assert.Contains(t, terms[0].MatchExpressions, core.NodeSelectorRequirement{
				Key:      nodefeature.AcceleratableFeatureLabelPrefix + "metax-c500.count",
				Operator: core.NodeSelectorOpGt,
				Values:   []string{"1"},
			})
		})

		t.Run("Mixed pool with external sharing disabled preserves distinct-card pin for Managed half", func(t *testing.T) {
			restore := nodefeature.ApplyExternalSharedConfigForTest(nil)
			defer restore()

			w := newPodWebhook(mkMixedIT(nodefeature.ManufacturerNVIDIA, "nvidia-h100"))
			pod := slicedPod(map[core.ResourceName]string{nvidiaShared: "2"})
			require.NoError(t, w.Default(context.Background(), pod))
			require.NotNil(t, pod.Spec.Affinity)
			terms := pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
			require.Len(t, terms, 1)
			assert.Contains(t, terms[0].MatchExpressions, core.NodeSelectorRequirement{
				Key:      nodefeature.AcceleratableFeatureLabelPrefix + "nvidia-h100.count",
				Operator: core.NodeSelectorOpGt,
				Values:   []string{"1"},
			})
		})
	})

	t.Run("required accelerator annotation validation", func(t *testing.T) {
		const nvidiaWhole = core.ResourceName("nvidia.com/gpu")
		cases := []struct {
			name        string
			annotations map[string]string
			wantErr     string
		}{
			{
				name:        "valid required-id",
				annotations: map[string]string{"device.gpustack.ai/accelerator.required-id": "GPU-0,GPU-1"},
			},
			{
				name:        "valid required-index",
				annotations: map[string]string{"device.gpustack.ai/accelerator.required-index": "0,2"},
			},
			{
				name:        "empty required-id rejected",
				annotations: map[string]string{"device.gpustack.ai/accelerator.required-id": " , "},
				wantErr:     "names no accelerator",
			},
			{
				name:        "blank element in required-id rejected",
				annotations: map[string]string{"device.gpustack.ai/accelerator.required-id": "GPU-0,"},
				wantErr:     "empty accelerator ID",
			},
			{
				name:        "empty required-index rejected",
				annotations: map[string]string{"device.gpustack.ai/accelerator.required-index": ""},
				wantErr:     "names no accelerator index",
			},
			{
				name:        "negative required-index rejected",
				annotations: map[string]string{"device.gpustack.ai/accelerator.required-index": "-1"},
				wantErr:     "invalid accelerator index",
			},
			{
				name:        "non-numeric required-index rejected",
				annotations: map[string]string{"device.gpustack.ai/accelerator.required-index": "0,bad"},
				wantErr:     "invalid accelerator index",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				pod := slicedPod(map[core.ResourceName]string{nvidiaWhole: "1"})
				pod.Annotations = tc.annotations
				errs := validatePodAcceleratorRequest(pod)
				if tc.wantErr == "" {
					assert.Empty(t, errs)
					return
				}
				require.NotEmpty(t, errs)
				assert.Contains(t, errs.ToAggregate().Error(), tc.wantErr)
			})
		}
	})
}

func TestPodWebhookAllocationRecordOnlyAfterCreate(t *testing.T) {
	webhook := newPodWebhook()
	pod := slicedPod(nil)
	original := pod.DeepCopy()
	const key = "device.gpustack.ai/accelerator.allocated"
	pod.Annotations = map[string]string{key: `{"main":{}}`}
	_, err := webhook.ValidateCreate(context.Background(), pod)
	require.True(t, kerrors.IsInvalid(err))
	require.ErrorContains(t, err, key)
	_, err = webhook.ValidateUpdate(context.Background(), original, pod)
	require.NoError(t, err)
}
