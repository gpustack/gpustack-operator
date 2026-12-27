package worker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/utils/ptr"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	ctrlreconcile "sigs.k8s.io/controller-runtime/pkg/reconcile"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"

	worker "gpustack.ai/gpustack/api/worker/v1"
	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/kubeclients/kubernetes/scheme"
	"gpustack.ai/gpustack/pkg/setting"
	"gpustack.ai/gpustack/pkg/setting/settingtest"
	"gpustack.ai/gpustack/pkg/system"
	"gpustack.ai/gpustack/pkg/systemname"
	workerctrl "gpustack.ai/gpustack/pkg/worker/controllers/worker"
	"gpustack.ai/gpustack/pkg/worker/settings"
)

func newInstanceWebhook(objs ...ctrlcli.Object) *InstanceWebhook {
	cli := ctrlfake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjects(objs...).
		Build()
	return &InstanceWebhook{Client: cli, APIReader: cli}
}

// sliceableDetail is the observed accelerator Detail that marks a fixture InstanceType as
// slice-ready: a manufacturer (so Status.Detail.AcceleratorReady is true) plus a non-zero logical
// slice count (so Status.Detail.IsLogicallySliceable is true). The webhook now reads sliceability and
// readiness from Status.Detail, so a slice-path fixture must set it.
var sliceableDetail = workercore.InstanceTypeDetail{
	Manufacturer: "nvidia",
	InstanceTypeAcceleratorDetail: workercore.InstanceTypeAcceleratorDetail{
		SlicedDetail: workercore.AcceleratorSlicedDetail{
			Logical: workercore.AcceleratorSlicedLogicalDetail{Count: 128},
		},
	},
}

// partitionedDetail is the observed accelerator Detail of a pool whose cards are all in a
// hardware partitioning mode: a manufacturer (so Status.Detail.AcceleratorReady is true), a
// per-card VRAM the partition sizing anchors on, no logical slice count (so
// Status.Detail.IsLogicallySliceable is false — a partitioned card serves no logical slice), and the
// profile inventory a partition request is validated against.
var partitionedDetail = workercore.InstanceTypeDetail{
	Manufacturer: "nvidia",
	InstanceTypeAcceleratorDetail: workercore.InstanceTypeAcceleratorDetail{
		Memory: "81920Mi", // 80Gi per card
		SlicedDetail: workercore.AcceleratorSlicedDetail{
			Physical: workercore.AcceleratorSlicedPhysicalDetail{
				Count: 2,
				Profiles: []workercore.AcceleratorSlicedPhysicalDetailProfile{
					{Name: "2g.20gb", Count: 4, MemoryMib: 20480},
					{Name: "3g.40gb", Count: 2, MemoryMib: 40960},
				},
			},
		},
	},
}

// partitionedInstanceType builds an all-partitioned pool: every card is in a partitioning mode,
// so the exclusive / shared / logical-slice views report a zero capacity (they are computed from
// unpartitioned cards only) while the partition view reports the instances the pool can host.
// The Detail is deep-copied: it carries the Profiles slice, and a shallow copy would share its
// backing array with the package-level fixture, so a test mutating a profile entry (making a
// profile unsizeable, say) would poison every InstanceType built afterwards in this binary.
func partitionedInstanceType(name string) *worker.InstanceType {
	return &worker.InstanceType{
		ObjectMeta: meta.ObjectMeta{Name: name},
		Spec: workercore.InstanceTypeSpec{
			Acceleratable: true,
			UnitResources: workercore.InstanceTypeUnitResources{CPU: "16", RAM: "40Gi"},
		},
		Status: workercore.InstanceTypeStatus{
			Detail: *partitionedDetail.DeepCopy(),
			AcceleratorPartitioned: workercore.InstanceTypePartitionedResource{
				InstanceTypeResource: workercore.InstanceTypeResource{
					OnceMaxRequest: resource.MustParse("2"), Capacity: resource.MustParse("4"),
				},
			},
		},
	}
}

// webhookInstance builds a valid Instance (with a volume so non-type validation
// passes) referencing the given InstanceType.
func webhookInstance(name, instType string) *workercore.Instance {
	return &workercore.Instance{
		ObjectMeta: meta.ObjectMeta{Namespace: "default", Name: name},
		Spec: workercore.InstanceSpec{
			Type:             instType,
			InstanceTemplate: workercore.InstanceTemplate{Image: "img"},
			Volume: workercore.InstanceVolume{
				Ephemeral: &workercore.InstanceEphemeralVolume{Capacity: resource.MustParse("10Gi")},
			},
		},
	}
}

func TestInstanceWebhook_ValidateCreate(t *testing.T) {
	cases := []struct {
		name string

		instType string
		stop     bool

		wantErr bool
	}{
		{
			name:     "stopped allows missing type",
			instType: "missing",
			stop:     true,
		},
		{
			name:     "running requires type",
			instType: "missing",
			wantErr:  true,
		},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			w := newInstanceWebhook()
			inst := webhookInstance("a", c.instType)
			if c.stop {
				inst.Spec.Stop = true
			}

			_, err := w.ValidateCreate(context.Background(), inst)
			if c.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// TestInstanceWebhook_ValidateCreate_NodePinUnreadable pins the half of the node-pin contract the
// table above cannot reach: a read that fails for a reason other than "not found" must come back as
// a retryable error, never as a rejection. A node the webhook simply could not look at is not a node
// that is absent, and treating the two alike would turn an apiserver hiccup into a permanent refusal
// of a perfectly good Instance.
func TestInstanceWebhook_ValidateCreate_NodePinUnreadable(t *testing.T) {
	const typeName = "generic-type"

	readFails := func(obj ctrlcli.Object, key ctrlcli.ObjectKey) error {
		if _, ok := obj.(*core.Node); ok && key.Name == "node-1" {
			return kerrors.NewInternalError(errors.New("etcd unavailable"))
		}
		return nil
	}
	cli := ctrlfake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjects(pinnedType(typeName)).
		WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c ctrlcli.WithWatch, key ctrlcli.ObjectKey,
				obj ctrlcli.Object, opts ...ctrlcli.GetOption,
			) error {
				if err := readFails(obj, key); err != nil {
					return err
				}
				return c.Get(ctx, key, obj, opts...)
			},
		}).
		Build()
	w := &InstanceWebhook{Client: cli, APIReader: cli}

	inst := webhookInstance("a", typeName)
	inst.Spec.NodeName = "node-1"

	_, err := w.ValidateCreate(context.Background(), inst)

	require.Error(t, err)
	assert.False(t, kerrors.IsInvalid(err),
		"an unreadable node is a retryable failure, not an invalid Instance")
	assert.Contains(t, err.Error(), "etcd unavailable", "the underlying read failure is reported")
}

// pinnedType builds the InstanceType a pinned Instance references. The pin is not validated against
// it — only the node's existence is checked — but a running Instance still requires the type to
// exist.
func pinnedType(name string) *worker.InstanceType {
	return &worker.InstanceType{
		ObjectMeta: meta.ObjectMeta{Name: name},
		Spec: workercore.InstanceTypeSpec{
			OS:   "linux",
			Arch: "amd64",
		},
	}
}

// TestInstanceWebhook_ValidateCreate_NodePin pins the whole of the node pin's admission contract:
// creation rejects a node that does not exist, so a typo is caught rather than leaving the Instance
// Pending forever, and nothing else about the node is checked. In particular a node outside the
// referenced InstanceType's pool is accepted by design — forbidding it would block pinning a
// card-less Instance (a model download, say) onto a specific accelerated node.
func TestInstanceWebhook_ValidateCreate_NodePin(t *testing.T) {
	const typeName = "generic-type"

	cases := []struct {
		name string

		nodeName   string
		nodeLabels map[string]string
		nodeAbsent bool
		stop       bool

		wantErr bool
	}{
		{
			name: "no pin",
		},
		{
			name:     "pin to an existing node",
			nodeName: "node-1",
		},
		{
			name:       "pin to a node that does not exist",
			nodeName:   "node-1",
			nodeAbsent: true,
			wantErr:    true,
		},
		{
			name:       "pin to an unmanaged node is accepted",
			nodeName:   "node-1",
			nodeLabels: map[string]string{},
		},
		{
			name:     "pin to a node outside the pool is accepted",
			nodeName: "node-1",
			nodeLabels: map[string]string{
				systemname.ManagedLabelKey: "true",
				core.LabelArchStable:       "arm64",
			},
		},
		{
			name:       "stopped instance still rejects a node that does not exist",
			nodeName:   "node-1",
			nodeAbsent: true,
			stop:       true,
			wantErr:    true,
		},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			objs := []ctrlcli.Object{pinnedType(typeName)}
			if c.nodeName != "" && !c.nodeAbsent {
				objs = append(objs, &core.Node{
					ObjectMeta: meta.ObjectMeta{Name: c.nodeName, Labels: c.nodeLabels},
				})
			}
			w := newInstanceWebhook(objs...)

			inst := webhookInstance("a", typeName)
			inst.Spec.NodeName = c.nodeName
			inst.Spec.Stop = c.stop

			_, err := w.ValidateCreate(context.Background(), inst)
			if c.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// TestInstanceWebhook_ValidateUpdate_NodePin pins the node pin's mutability contract — frozen while
// the Instance runs, free while it is stopped — and that no update path re-checks the node. A pin
// whose node has since gone away still starts: the Pod then stays Pending with the scheduler's own
// reason instead of the start being blocked.
func TestInstanceWebhook_ValidateUpdate_NodePin(t *testing.T) {
	const typeName = "generic-type"

	cases := []struct {
		name string

		oldNodeName string
		newNodeName string
		oldStop     bool
		newStop     bool
		nodeAbsent  bool

		wantErr bool
	}{
		{
			name:        "running instance cannot change the pin",
			oldNodeName: "node-1",
			newNodeName: "node-2",
			wantErr:     true,
		},
		{
			name:        "running instance may keep the pin",
			oldNodeName: "node-1",
			newNodeName: "node-1",
		},
		{
			name:        "stopped instance may change the pin",
			oldNodeName: "node-1",
			newNodeName: "node-2",
			oldStop:     true,
			newStop:     true,
		},
		{
			name:        "start accepts a pin",
			oldNodeName: "node-2",
			newNodeName: "node-2",
			oldStop:     true,
		},
		{
			name:        "start accepts a pin whose node is gone",
			oldNodeName: "node-2",
			newNodeName: "node-2",
			oldStop:     true,
			nodeAbsent:  true,
		},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			objs := []ctrlcli.Object{pinnedType(typeName)}
			if !c.nodeAbsent {
				objs = append(objs, &core.Node{
					ObjectMeta: meta.ObjectMeta{Name: c.newNodeName},
				})
			}
			w := newInstanceWebhook(objs...)

			instOld := webhookInstance("a", typeName)
			instOld.Spec.NodeName = c.oldNodeName
			instOld.Spec.Stop = c.oldStop
			if c.oldStop {
				instOld.Status.Phase = workerctrl.InstancePhaseStopped
			}
			inst := instOld.DeepCopy()
			inst.Spec.NodeName = c.newNodeName
			inst.Spec.Stop = c.newStop

			_, err := w.ValidateUpdate(context.Background(), instOld, inst)
			if c.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// TestInstanceWebhook_ValidateCreate_AdditionalVolumes pins what an additional volume entry must
// look like for the backing Pod to be constructible: an absolute mount path that neither repeats
// another entry's nor shadows the workspace, exactly one source, a relative sub path that cannot
// escape the volume, and a reference carrying a name an object could actually have. The referenced
// object itself is not looked up, matching spec.volume.persistent.
func TestInstanceWebhook_ValidateCreate_AdditionalVolumes(t *testing.T) {
	const typeName = "generic-type"

	ref := func(name string) *core.LocalObjectReference {
		return &core.LocalObjectReference{Name: name}
	}

	cases := []struct {
		name string

		volumes []workercore.InstanceAdditionalVolume

		wantErr bool
	}{
		{
			name: "no additional volumes",
		},
		{
			name: "a persistent source",
			volumes: []workercore.InstanceAdditionalVolume{
				{MountPath: "/data", Persistent: ref("dataset")},
			},
		},
		{
			name: "a config map source, read-only by sub path",
			volumes: []workercore.InstanceAdditionalVolume{
				{MountPath: "/etc/app", ReadOnly: true, SubPath: "conf", ConfigMap: ref("app-config")},
			},
		},
		{
			name: "a secret source",
			volumes: []workercore.InstanceAdditionalVolume{
				{MountPath: "/var/run/creds", Secret: ref("app-creds")},
			},
		},
		{
			name: "a host path source",
			volumes: []workercore.InstanceAdditionalVolume{
				{MountPath: "/host/models", HostPath: &core.HostPathVolumeSource{Path: "/mnt/models"}},
			},
		},
		{
			name: "several entries at distinct paths",
			volumes: []workercore.InstanceAdditionalVolume{
				{MountPath: "/data", Persistent: ref("dataset")},
				{MountPath: "/models", Persistent: ref("models")},
			},
		},
		{
			name: "a missing mount path",
			volumes: []workercore.InstanceAdditionalVolume{
				{Persistent: ref("dataset")},
			},
			wantErr: true,
		},
		{
			name: "a relative mount path",
			volumes: []workercore.InstanceAdditionalVolume{
				{MountPath: "data", Persistent: ref("dataset")},
			},
			wantErr: true,
		},
		{
			name: "a duplicated mount path",
			volumes: []workercore.InstanceAdditionalVolume{
				{MountPath: "/data", Persistent: ref("dataset")},
				{MountPath: "/data", Persistent: ref("models")},
			},
			wantErr: true,
		},
		{
			name: "a mount path shadowing the workspace",
			volumes: []workercore.InstanceAdditionalVolume{
				{MountPath: "/workspace", Persistent: ref("dataset")},
			},
			wantErr: true,
		},
		{
			name: "no source",
			volumes: []workercore.InstanceAdditionalVolume{
				{MountPath: "/data"},
			},
			wantErr: true,
		},
		{
			name: "two sources",
			volumes: []workercore.InstanceAdditionalVolume{
				{MountPath: "/data", Persistent: ref("dataset"), ConfigMap: ref("app-config")},
			},
			wantErr: true,
		},
		{
			name: "an absolute sub path",
			volumes: []workercore.InstanceAdditionalVolume{
				{MountPath: "/data", SubPath: "/conf", Persistent: ref("dataset")},
			},
			wantErr: true,
		},
		{
			name: "a sub path escaping the volume",
			volumes: []workercore.InstanceAdditionalVolume{
				{MountPath: "/data", SubPath: "conf/../../etc", Persistent: ref("dataset")},
			},
			wantErr: true,
		},
		{
			name: "an unnamed reference",
			volumes: []workercore.InstanceAdditionalVolume{
				{MountPath: "/data", Persistent: ref("")},
			},
			wantErr: true,
		},
		{
			// A name no object could carry is rejected here, because nothing downstream does:
			// the Pod is admitted and then wedges on a mount that can never succeed. Existence
			// is still not checked.
			name: "a reference no object could ever carry",
			volumes: []workercore.InstanceAdditionalVolume{
				{MountPath: "/etc/app", ConfigMap: ref("App_Config")},
			},
			wantErr: true,
		},
		{
			name: "an empty host path",
			volumes: []workercore.InstanceAdditionalVolume{
				{MountPath: "/host/models", HostPath: &core.HostPathVolumeSource{}},
			},
			wantErr: true,
		},
		{
			name: "a non-canonical mount path shadowing the workspace",
			volumes: []workercore.InstanceAdditionalVolume{
				{MountPath: "/workspace/.", Persistent: ref("dataset")},
			},
			wantErr: true,
		},
		{
			name: "mount paths that differ textually but resolve to one place",
			volumes: []workercore.InstanceAdditionalVolume{
				{MountPath: "/data", Persistent: ref("dataset")},
				{MountPath: "/tmp/../data", Persistent: ref("models")},
			},
			wantErr: true,
		},
		{
			name: "a host path stepping back out of its parent",
			volumes: []workercore.InstanceAdditionalVolume{
				{MountPath: "/host/etc", HostPath: &core.HostPathVolumeSource{Path: "/tmp/../etc"}},
			},
			wantErr: true,
		},
		{
			name: "a relative host path",
			volumes: []workercore.InstanceAdditionalVolume{
				{MountPath: "/host/models", HostPath: &core.HostPathVolumeSource{Path: "models"}},
			},
			wantErr: true,
		},
		{
			name: "an unsupported host path type",
			volumes: []workercore.InstanceAdditionalVolume{
				{MountPath: "/host/models", HostPath: &core.HostPathVolumeSource{
					Path: "/mnt/models",
					Type: ptr.To[core.HostPathType]("Bogus"),
				}},
			},
			wantErr: true,
		},
		{
			name: "a supported host path type",
			volumes: []workercore.InstanceAdditionalVolume{
				{MountPath: "/host/models", HostPath: &core.HostPathVolumeSource{
					Path: "/mnt/models",
					Type: ptr.To(core.HostPathDirectoryOrCreate),
				}},
			},
		},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			inst := webhookInstance("a", typeName)
			inst.Spec.VolumeMount = "/workspace"
			inst.Spec.AdditionalVolumes = c.volumes

			// The shape rules are asserted on their own, so a host path entry is judged by its
			// path and type here rather than by the administrator gate that governs it separately.
			errs := validateAdditionalVolumes(inst)
			if c.wantErr {
				assert.NotEmpty(t, errs)
			} else {
				assert.Empty(t, errs)
			}
		})
	}

	t.Run("wired into create", func(t *testing.T) {
		w := newInstanceWebhook(pinnedType(typeName))

		inst := webhookInstance("a", typeName)
		inst.Spec.VolumeMount = "/workspace"
		inst.Spec.AdditionalVolumes = []workercore.InstanceAdditionalVolume{
			{MountPath: "/data", Persistent: ref("dataset")},
			{MountPath: "/data", Persistent: ref("models")},
		}

		_, err := w.ValidateCreate(context.Background(), inst)
		assert.Error(t, err, "create runs the shape rules")
	})
}

// TestInstanceWebhook_ValidateUpdate_AdditionalVolumes pins that the list is frozen while the
// Instance runs and free while it is stopped, and that starting re-checks it — an entry edited into
// an unbuildable shape while stopped would otherwise yield a Pod the API server refuses on every
// reconcile, unlike the node pin, whose worst case is merely staying Pending.
func TestInstanceWebhook_ValidateUpdate_AdditionalVolumes(t *testing.T) {
	const typeName = "generic-type"

	valid := []workercore.InstanceAdditionalVolume{
		{MountPath: "/data", Persistent: &core.LocalObjectReference{Name: "dataset"}},
	}
	invalid := []workercore.InstanceAdditionalVolume{
		{MountPath: "/data"},
	}

	cases := []struct {
		name string

		oldVolumes []workercore.InstanceAdditionalVolume
		newVolumes []workercore.InstanceAdditionalVolume
		oldStop    bool
		newStop    bool

		wantErr bool
	}{
		{
			name:       "running instance cannot change the list",
			newVolumes: valid,
			wantErr:    true,
		},
		{
			name:       "running instance may keep the list",
			oldVolumes: valid,
			newVolumes: valid,
		},
		{
			name:       "stopped instance may change the list",
			newVolumes: valid,
			oldStop:    true,
			newStop:    true,
		},
		{
			name:       "start accepts a valid list",
			oldVolumes: valid,
			newVolumes: valid,
			oldStop:    true,
		},
		{
			name:       "start rejects a list edited while stopped into an unbuildable shape",
			oldVolumes: invalid,
			newVolumes: invalid,
			oldStop:    true,
			wantErr:    true,
		},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			w := newInstanceWebhook(pinnedType(typeName))

			instOld := webhookInstance("a", typeName)
			instOld.Spec.VolumeMount = "/workspace"
			instOld.Spec.AdditionalVolumes = c.oldVolumes
			instOld.Spec.Stop = c.oldStop
			if c.oldStop {
				instOld.Status.Phase = workerctrl.InstancePhaseStopped
			}
			inst := instOld.DeepCopy()
			inst.Spec.AdditionalVolumes = c.newVolumes
			inst.Spec.Stop = c.newStop

			_, err := w.ValidateUpdate(context.Background(), instOld, inst)
			if c.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// TestValidateHostAccess pins the administrator gates over the full cross-product of what is allowed
// and what is requested, which is what proves each setting gates only its own field: allowing host
// paths must not allow privileged mode, and the reverse. The rule is exercised directly over resolved
// booleans, so no setting is seeded into the un-flushable 30s value cache.
func TestValidateHostAccess(t *testing.T) {
	hostPathVolume := workercore.InstanceAdditionalVolume{
		MountPath: "/host/models",
		HostPath:  &core.HostPathVolumeSource{Path: "/mnt/models"},
	}
	plainVolume := workercore.InstanceAdditionalVolume{
		MountPath:  "/data",
		Persistent: &core.LocalObjectReference{Name: "dataset"},
	}

	cases := []struct {
		name string

		privilegedAllowed bool
		hostPathAllowed   bool
		privileged        bool
		hostPath          bool

		// held gives the change an old object carrying the same escapes, so the rule judges what is
		// taken rather than what is carried. heldOnly narrows that to one escape, repointsHost keeps
		// the entry but aims it at another node path, reordersAll moves it within the list, and the
		// heldHost/wantHost pair spells out the grant on each side when the two differ in reach.
		held         bool
		heldOnly     string
		repointsHost bool
		reordersAll  bool
		heldHost     *workercore.InstanceAdditionalVolume
		wantHost     *workercore.InstanceAdditionalVolume

		wantFields []string
	}{
		{name: "nothing requested, nothing allowed"},
		{name: "nothing requested, both allowed", privilegedAllowed: true, hostPathAllowed: true},
		{
			name:       "privileged requested, nothing allowed",
			privileged: true,
			wantFields: []string{"spec.privileged"},
		},
		{
			name:              "privileged requested and allowed",
			privilegedAllowed: true,
			privileged:        true,
		},
		{
			name:            "privileged requested, only host paths allowed",
			hostPathAllowed: true,
			privileged:      true,
			wantFields:      []string{"spec.privileged"},
		},
		{
			name:       "host path requested, nothing allowed",
			hostPath:   true,
			wantFields: []string{"spec.additionalVolumes[1].hostPath"},
		},
		{
			name:            "host path requested and allowed",
			hostPathAllowed: true,
			hostPath:        true,
		},
		{
			name:              "host path requested, only privileged allowed",
			privilegedAllowed: true,
			hostPath:          true,
			wantFields:        []string{"spec.additionalVolumes[1].hostPath"},
		},
		{
			name:       "both requested, nothing allowed",
			privileged: true,
			hostPath:   true,
			wantFields: []string{"spec.privileged", "spec.additionalVolumes[1].hostPath"},
		},
		{
			name:              "both requested, only privileged allowed",
			privilegedAllowed: true,
			privileged:        true,
			hostPath:          true,
			wantFields:        []string{"spec.additionalVolumes[1].hostPath"},
		},
		{
			name:            "both requested, only host paths allowed",
			hostPathAllowed: true,
			privileged:      true,
			hostPath:        true,
			wantFields:      []string{"spec.privileged"},
		},
		{
			name:              "both requested and allowed",
			privilegedAllowed: true,
			hostPathAllowed:   true,
			privileged:        true,
			hostPath:          true,
		},
		// Holding an escape already is what a gate turned off must not undo, so each held case is
		// the denied one above with the escape carried over from the old object.
		{
			name:       "privileged already held, nothing allowed",
			held:       true,
			privileged: true,
		},
		{
			name:     "host path already held, nothing allowed",
			held:     true,
			hostPath: true,
		},
		{
			name:       "both already held, nothing allowed",
			held:       true,
			privileged: true,
			hostPath:   true,
		},
		{
			// Holding one escape says nothing about the other: the old object here carries only
			// what it is allowed to, and the new one reaches for the second as well.
			name:       "privileged held, a host path taken alongside it",
			held:       true,
			heldOnly:   "privileged",
			privileged: true,
			hostPath:   true,
			wantFields: []string{"spec.additionalVolumes[1].hostPath"},
		},
		{
			// Repointing a held entry at another node path is taking a new escape, not keeping one.
			name:         "a held host path repointed elsewhere",
			held:         true,
			hostPath:     true,
			repointsHost: true,
			wantFields:   []string{"spec.additionalVolumes[1].hostPath"},
		},
		{
			// Matching by value rather than by index is what makes the rule survive an edit to the
			// rest of the list: the same node path at a new position is the escape it already had.
			name:        "a held host path moved to another position",
			held:        true,
			hostPath:    true,
			reordersAll: true,
		},
		{
			// The grant is the whole mount, not just the node path. Holding one subtree read-only
			// must not license the same path whole and writable, or the gate can be walked open one
			// harmless-looking mount at a time.
			name:       "a held sub path widened to the whole volume",
			held:       true,
			hostPath:   true,
			heldHost:   &workercore.InstanceAdditionalVolume{MountPath: "/host/models", SubPath: "safe", ReadOnly: true, HostPath: &core.HostPathVolumeSource{Path: "/"}},
			wantHost:   &workercore.InstanceAdditionalVolume{MountPath: "/host/all", HostPath: &core.HostPathVolumeSource{Path: "/"}},
			wantFields: []string{"spec.additionalVolumes[1].hostPath"},
		},
		{
			name:       "a held read-only mount turned writable",
			held:       true,
			hostPath:   true,
			heldHost:   &workercore.InstanceAdditionalVolume{MountPath: "/host/models", ReadOnly: true, HostPath: &core.HostPathVolumeSource{Path: "/mnt/models"}},
			wantHost:   &workercore.InstanceAdditionalVolume{MountPath: "/host/models", HostPath: &core.HostPathVolumeSource{Path: "/mnt/models"}},
			wantFields: []string{"spec.additionalVolumes[1].hostPath"},
		},
		{
			// Narrowing is the other direction and costs the Instance nothing it had, so it passes.
			name:     "a held mount narrowed to a read-only sub path",
			held:     true,
			hostPath: true,
			heldHost: &workercore.InstanceAdditionalVolume{MountPath: "/host/models", HostPath: &core.HostPathVolumeSource{Path: "/mnt/models"}},
			wantHost: &workercore.InstanceAdditionalVolume{MountPath: "/host/models", SubPath: "sub", ReadOnly: true, HostPath: &core.HostPathVolumeSource{Path: "/mnt/models"}},
		},
		{
			// A held sub path covers what lies beneath it: going deeper exposes strictly less, so
			// the rule must not read it as reaching for something new.
			name:     "a held sub path narrowed to one beneath it",
			held:     true,
			hostPath: true,
			heldHost: &workercore.InstanceAdditionalVolume{MountPath: "/host/models", SubPath: "safe", HostPath: &core.HostPathVolumeSource{Path: "/mnt/models"}},
			wantHost: &workercore.InstanceAdditionalVolume{MountPath: "/host/models", SubPath: "safe/deeper", HostPath: &core.HostPathVolumeSource{Path: "/mnt/models"}},
		},
		{
			// A sibling is not beneath it, however much of its name it shares.
			name:       "a held sub path swapped for a sibling",
			held:       true,
			hostPath:   true,
			heldHost:   &workercore.InstanceAdditionalVolume{MountPath: "/host/models", SubPath: "safe", HostPath: &core.HostPathVolumeSource{Path: "/mnt/models"}},
			wantHost:   &workercore.InstanceAdditionalVolume{MountPath: "/host/models", SubPath: "safer", HostPath: &core.HostPathVolumeSource{Path: "/mnt/models"}},
			wantFields: []string{"spec.additionalVolumes[1].hostPath"},
		},
		{
			// Kubernetes reads an absent Type and an empty one as the same unset kind, so a client
			// that spells it out must not be told it is asking for a different node path.
			name:     "a held mount respelled with an explicit unset type",
			held:     true,
			hostPath: true,
			heldHost: &workercore.InstanceAdditionalVolume{MountPath: "/host/models", HostPath: &core.HostPathVolumeSource{Path: "/mnt/models"}},
			wantHost: &workercore.InstanceAdditionalVolume{MountPath: "/host/models", HostPath: &core.HostPathVolumeSource{Path: "/mnt/models", Type: ptr.To(core.HostPathUnset)}},
		},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			inst := webhookInstance("a", "generic-type")
			inst.Spec.Privileged = c.privileged
			// The plain volume goes first so a rejection has to carry the offending index.
			inst.Spec.AdditionalVolumes = []workercore.InstanceAdditionalVolume{plainVolume}
			if c.hostPath {
				hp := hostPathVolume
				switch {
				case c.wantHost != nil:
					hp = *c.wantHost
				case c.repointsHost:
					hp.HostPath = &core.HostPathVolumeSource{Path: "/mnt/elsewhere"}
				}
				inst.Spec.AdditionalVolumes = append(inst.Spec.AdditionalVolumes, hp)
			}
			if c.reordersAll {
				// The host path now leads and the plain entry trails, so a rule keyed on the index
				// would see a fresh escape at position 0 where the old object had none.
				slices.Reverse(inst.Spec.AdditionalVolumes)
			}

			// The old object holds whatever the case says it already had, so the rule sees the
			// escapes this change TAKES rather than the ones it merely carries.
			var instOld *workercore.Instance
			if c.held {
				instOld = webhookInstance("a", "generic-type")
				instOld.Spec.Privileged = c.privileged
				instOld.Spec.AdditionalVolumes = []workercore.InstanceAdditionalVolume{plainVolume}
				if c.hostPath && c.heldOnly != "privileged" {
					heldHost := hostPathVolume
					if c.heldHost != nil {
						heldHost = *c.heldHost
					}
					instOld.Spec.AdditionalVolumes = append(
						instOld.Spec.AdditionalVolumes, heldHost,
					)
				}
				if c.heldOnly == "privileged" {
					instOld.Spec.Privileged = true
				}
			}

			errs := validateHostAccess(instOld, inst, c.privilegedAllowed, c.hostPathAllowed)

			got := make([]string, 0, len(errs))
			for _, e := range errs {
				assert.Equal(t, field.ErrorTypeForbidden, e.Type, "a gate rejects as forbidden")
				got = append(got, e.Field)
			}
			assert.Equal(t, c.wantFields, nonEmpty(got), "rejected fields")
		})
	}
}

// nonEmpty normalizes an empty slice to nil so a table case can leave its expectation unset.
func nonEmpty(s []string) []string {
	if len(s) == 0 {
		return nil
	}
	return s
}

// TestInstanceWebhook_HostAccessGates pins the gates' wiring on both verbs, where both settings
// resolve to their default (off). A create asking for either escape is rejected; so is an update
// that adds one the Instance did not already hold, including the patch that restarts it. An escape
// it does hold is never re-judged, so it stays editable while stopped and restartable — which is
// what keeps an administrator's later change from stranding it.
//
// Both settings are at the same default here, so this cannot tell which setting feeds which
// parameter — seeding them apart would cache a value for 30s with no flush and leak into every later
// test in the package. That one reading is left to the e2e suite's node-pin case, which runs with the
// two settings at different values and asserts each gate covers only its own field.
func TestInstanceWebhook_HostAccessGates(t *testing.T) {
	const typeName = "generic-type"

	hostPathVolume := workercore.InstanceAdditionalVolume{
		MountPath: "/host/models",
		HostPath:  &core.HostPathVolumeSource{Path: "/mnt/models"},
	}

	t.Run("create rejects privileged while the gate is off", func(t *testing.T) {
		w := newInstanceWebhook(pinnedType(typeName))
		inst := webhookInstance("a", typeName)
		inst.Spec.Privileged = true

		_, err := w.ValidateCreate(context.Background(), inst)
		assert.Error(t, err)
	})

	t.Run("create rejects a host path while the gate is off", func(t *testing.T) {
		w := newInstanceWebhook(pinnedType(typeName))
		inst := webhookInstance("a", typeName)
		inst.Spec.VolumeMount = "/workspace"
		inst.Spec.AdditionalVolumes = []workercore.InstanceAdditionalVolume{hostPathVolume}

		_, err := w.ValidateCreate(context.Background(), inst)
		assert.Error(t, err)
	})

	t.Run("create accepts an instance requesting neither", func(t *testing.T) {
		w := newInstanceWebhook(pinnedType(typeName))

		_, err := w.ValidateCreate(context.Background(), webhookInstance("a", typeName))
		assert.NoError(t, err)
	})

	// Taking an escape the Instance did not already hold is a create, whichever verb delivers it.
	// Without this, the gates protect nothing at all: an Instance created stopped and empty is
	// accepted because it asks for nothing, and a single patch then grants it both escapes while
	// both settings are off.
	t.Run("update rejects an escape the instance did not already hold", func(t *testing.T) {
		stoppedPlain := func() *workercore.Instance {
			inst := webhookInstance("a", typeName)
			inst.Spec.VolumeMount = "/workspace"
			inst.Spec.Stop = true
			inst.Status.Phase = workerctrl.InstancePhaseStopped
			return inst
		}

		t.Run("privileged turned on while stopped", func(t *testing.T) {
			w := newInstanceWebhook(pinnedType(typeName))
			instOld := stoppedPlain()
			inst := instOld.DeepCopy()
			inst.Spec.Privileged = true

			_, err := w.ValidateUpdate(context.Background(), instOld, inst)
			assert.Error(t, err)
		})

		t.Run("a host path added while stopped", func(t *testing.T) {
			w := newInstanceWebhook(pinnedType(typeName))
			instOld := stoppedPlain()
			inst := instOld.DeepCopy()
			inst.Spec.AdditionalVolumes = []workercore.InstanceAdditionalVolume{hostPathVolume}

			_, err := w.ValidateUpdate(context.Background(), instOld, inst)
			assert.Error(t, err)
		})

		t.Run("both taken in the same patch that restarts it", func(t *testing.T) {
			w := newInstanceWebhook(pinnedType(typeName))
			instOld := stoppedPlain()
			inst := instOld.DeepCopy()
			inst.Spec.Stop = false
			inst.Spec.Privileged = true
			inst.Spec.AdditionalVolumes = []workercore.InstanceAdditionalVolume{hostPathVolume}

			_, err := w.ValidateUpdate(context.Background(), instOld, inst)
			assert.Error(t, err)
		})
	})

	t.Run("update never gates an escape the instance already holds", func(t *testing.T) {
		// An Instance created while the gates were on: privileged, with a host path mount.
		instOld := webhookInstance("a", typeName)
		instOld.Spec.VolumeMount = "/workspace"
		instOld.Spec.Privileged = true
		instOld.Spec.AdditionalVolumes = []workercore.InstanceAdditionalVolume{hostPathVolume}

		t.Run("while running", func(t *testing.T) {
			w := newInstanceWebhook(pinnedType(typeName))
			inst := instOld.DeepCopy()
			inst.Spec.DisplayName = "renamed"

			_, err := w.ValidateUpdate(context.Background(), instOld, inst)
			assert.NoError(t, err)
		})

		t.Run("while stopped", func(t *testing.T) {
			w := newInstanceWebhook(pinnedType(typeName))
			stopped := instOld.DeepCopy()
			stopped.Spec.Stop = true
			stopped.Status.Phase = workerctrl.InstancePhaseStopped
			inst := stopped.DeepCopy()
			inst.Spec.Image = "other"

			_, err := w.ValidateUpdate(context.Background(), stopped, inst)
			assert.NoError(t, err)
		})

		t.Run("on restart", func(t *testing.T) {
			w := newInstanceWebhook(pinnedType(typeName))
			stopped := instOld.DeepCopy()
			stopped.Spec.Stop = true
			stopped.Status.Phase = workerctrl.InstancePhaseStopped
			inst := stopped.DeepCopy()
			inst.Spec.Stop = false

			_, err := w.ValidateUpdate(context.Background(), stopped, inst)
			assert.NoError(t, err)
		})
	})
}

// TestHostAccessAllowed pins how a host-access gate is read: a stored value is honored, and a
// setting that cannot be read denies even when its default is true, where a plain bool read
// returns that default.
func TestHostAccessAllowed(t *testing.T) {
	cases := []struct {
		name   string
		defVal string
		stored string // empty stores no value, so the read fails
		want   bool
	}{
		{name: "default true, unreadable", defVal: "true", want: false},
		{name: "default false, unreadable", defVal: "false", want: false},
		{name: "stored true", defVal: "false", stored: "true", want: true},
		{name: "stored false under default true", defVal: "true", stored: "false", want: false},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			name := fmt.Sprintf("test-host-access-gate-%d", i)
			s := setting.Settings{}.New(name, "", setting.PropPrivate, setting.InitializeFrom(c.defVal), setting.AllowBool())
			if c.stored != "" {
				settingtest.MergeDelegatedSettings(t, map[string]string{name: c.stored})
			} else {
				_, err := s.ValueBool(context.Background())
				require.Error(t, err, "this case needs a read that fails")
			}

			assert.Equal(t, c.want, hostAccessAllowed(context.Background(), s))
		})
	}
}

// TestHostAccessGates_DenyOnFailedRead pins that every Instance and ModelDeployment host-access gate
// denies on a failed settings read, with both settings seeded to default true. A setting's default
// is fixed when the package initializes, so the case re-runs itself in a child process that seeds
// both through the environment; its reads fail because the loopback client holds no Secret.
func TestHostAccessGates_DenyOnFailedRead(t *testing.T) {
	const childEnv = "GPUSTACK_TEST_HOST_ACCESS_DEFAULTS_ON"
	if os.Getenv(childEnv) == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestHostAccessGates_DenyOnFailedRead$", "-test.count=1", "-test.v")
		cmd.Env = append(os.Environ(), childEnv+"=1",
			"GPUSTACK_INSTANCE_PRIVILEGED_ALLOWED=true",
			"GPUSTACK_INSTANCE_HOST_PATH_VOLUME_ALLOWED=true")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "child run failed:\n%s", out)
		// A child that matched no test also exits zero.
		require.Contains(t, string(out), "--- PASS: TestHostAccessGates_DenyOnFailedRead", "child run:\n%s", out)
		return
	}

	// Baseline: both defaults are on here, and a plain bool read of either returns that default, so a
	// gate read that way would allow.
	for _, s := range []setting.Setting{settings.InstancePrivilegedAllowed, settings.InstanceHostPathVolumeAllowed} {
		require.Equal(t, "true", s.DefaultValue(), s.Name())
		_, err := s.ValueBool(context.Background())
		require.Error(t, err, "%s must be unreadable", s.Name())
		require.True(t, s.ShouldValueBool(context.Background()), s.Name())
	}

	cases := []struct {
		name       string
		deployment bool
		update     bool
		privileged bool
		want       string
	}{
		{name: "instance create privileged", privileged: true, want: "privileged mode is not allowed"},
		{name: "instance create host path", want: "mounting a host path is not allowed"},
		{name: "instance update privileged", update: true, privileged: true, want: "privileged mode is not allowed"},
		{name: "instance update host path", update: true, want: "mounting a host path is not allowed"},
		{name: "deployment create privileged", deployment: true, privileged: true, want: "privileged mode is not allowed"},
		{name: "deployment create host path", deployment: true, want: "mounting a host path is not allowed"},
		{name: "deployment update privileged", deployment: true, update: true, privileged: true, want: "privileged mode is not allowed"},
		{name: "deployment update host path", deployment: true, update: true, want: "mounting a host path is not allowed"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var err error
			if c.deployment {
				err = validateDeploymentTakingHostAccess(c.update, c.privileged)
			} else {
				err = validateInstanceTakingHostAccess(c.update, c.privileged)
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), c.want)
		})
	}
}

// validateInstanceTakingHostAccess validates an Instance that takes privileged mode or a host path
// mount, on create or on an update of a stopped Instance that held neither.
func validateInstanceTakingHostAccess(update, privileged bool) error {
	const typeName = "generic-type"
	w := newInstanceWebhook(pinnedType(typeName))
	old := webhookInstance("a", typeName)
	old.Spec.VolumeMount = "/workspace"
	old.Spec.Stop = true
	old.Status.Phase = workerctrl.InstancePhaseStopped
	inst := old.DeepCopy()
	if privileged {
		inst.Spec.Privileged = true
	} else {
		inst.Spec.AdditionalVolumes = []workercore.InstanceAdditionalVolume{{
			MountPath: "/host/models", HostPath: &core.HostPathVolumeSource{Path: "/mnt/models"},
		}}
	}
	if update {
		_, err := w.ValidateUpdate(context.Background(), old, inst)
		return err
	}
	_, err := w.ValidateCreate(context.Background(), inst)
	return err
}

// validateDeploymentTakingHostAccess validates a ModelDeployment whose role takes privileged mode or
// a host path mount, on create or on an update of a deployment that held neither.
func validateDeploymentTakingHostAccess(update, privileged bool) error {
	w := newModelDeploymentWebhookWith(nil)
	old := modelDeployment(workercore.ModelDeploymentEngineVLLM)
	md := old.DeepCopy()
	if privileged {
		md.Spec.Roles[0].Privileged = true
	} else {
		md.Spec.Roles[0].AdditionalVolumes = []workercore.ModelDeploymentAdditionalVolume{{
			MountPath: "/driver", HostPath: &core.HostPathVolumeSource{Path: "/usr/local/driver"},
		}}
	}
	if update {
		_, err := w.ValidateUpdate(context.Background(), old, md)
		return err
	}
	_, err := w.ValidateCreate(context.Background(), md)
	return err
}

// TestInstanceWebhook_ValidateCreate_SlicedPercentages pins the sliced request
// contract: the memory/compute percentages must be in [0,100] and are independent
// of each other.
func TestInstanceWebhook_ValidateCreate_SlicedPercentages(t *testing.T) {
	const typeName = "sliced-8s"

	cases := []struct {
		name             string
		memPct, coresPct int32
		wantErr          bool
	}{
		{name: "equal budgets allowed", memPct: 20, coresPct: 20},
		{name: "compute larger than memory allowed", memPct: 20, coresPct: 50},
		{name: "whole-card slice allowed", memPct: 100, coresPct: 100},
		{name: "no slice allowed", memPct: 0, coresPct: 0},
		{name: "compute smaller than memory allowed", memPct: 50, coresPct: 20},
		{name: "memory above 100 rejected", memPct: 101, coresPct: 101, wantErr: true},
		{name: "compute above 100 rejected", memPct: 20, coresPct: 101, wantErr: true},
		{name: "negative memory rejected", memPct: -1, wantErr: true},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			instType := &worker.InstanceType{
				ObjectMeta: meta.ObjectMeta{Name: typeName},
				Spec: workercore.InstanceTypeSpec{
					Acceleratable: true,
				},
				Status: workercore.InstanceTypeStatus{
					Detail:      sliceableDetail,
					Accelerator: workercore.InstanceTypeResource{OnceMaxRequest: resource.MustParse("4"), Capacity: resource.MustParse("4")},
				},
			}
			w := newInstanceWebhook(instType)

			inst := webhookInstance("a", typeName)
			acc := resource.MustParse("1")
			inst.Spec.Resources = &workercore.InstanceResources{
				Accelerator:                       &acc,
				AcceleratorSlicedMemoryPercentage: c.memPct,
				AcceleratorSlicedCoresPercentage:  c.coresPct,
			}

			_, err := w.ValidateCreate(context.Background(), inst)
			if c.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// TestInstanceWebhook_ValidateCreate_ResourceCaps pins that a Create is rejected when
// the request exceeds the InstanceType's per-unit RAM (unitRAM × count) or its
// LocalStorage, and accepted within those caps. The count is the accelerator request
// for an acceleratable type, else the CPU request.
func TestInstanceWebhook_ValidateCreate_ResourceCaps(t *testing.T) {
	const typeName = "gpustack-generic-linux-amd64"

	cases := []struct {
		name          string
		acceleratable bool
		unitRAM       string
		localCap      string
		count         int64
		ram           string
		localStorage  string
		wantErr       bool
	}{
		{name: "non-accel RAM within cap", unitRAM: "2Gi", localCap: "64Gi", count: 2, ram: "4Gi", localStorage: "32Gi"},
		{name: "non-accel RAM over cap", unitRAM: "2Gi", localCap: "64Gi", count: 2, ram: "5Gi", localStorage: "32Gi", wantErr: true},
		{name: "non-accel local storage over cap", unitRAM: "2Gi", localCap: "64Gi", count: 2, ram: "4Gi", localStorage: "100Gi", wantErr: true},
		{name: "accel within caps", acceleratable: true, unitRAM: "4Gi", localCap: "128Gi", count: 2, ram: "8Gi", localStorage: "64Gi"},
		{name: "accel RAM over cap", acceleratable: true, unitRAM: "4Gi", localCap: "128Gi", count: 2, ram: "16Gi", localStorage: "64Gi", wantErr: true},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			instType := &worker.InstanceType{
				ObjectMeta: meta.ObjectMeta{Name: typeName},
				Spec: workercore.InstanceTypeSpec{
					Acceleratable: c.acceleratable,
					UnitResources: workercore.InstanceTypeUnitResources{CPU: "1", RAM: c.unitRAM},
					LocalStorage:  c.localCap,
				},
				Status: workercore.InstanceTypeStatus{
					Accelerator: workercore.InstanceTypeResource{OnceMaxRequest: resource.MustParse("100"), Capacity: resource.MustParse("100")},
					CPU:         workercore.InstanceTypeResource{OnceMaxRequest: resource.MustParse("100"), Capacity: resource.MustParse("100")},
				},
			}
			w := newInstanceWebhook(instType)

			inst := webhookInstance("a", typeName)
			ram := resource.MustParse(c.ram)
			local := resource.MustParse(c.localStorage)
			cnt := resource.NewQuantity(c.count, resource.DecimalSI)
			res := &workercore.InstanceResources{RAM: ram, LocalStorage: local}
			if c.acceleratable {
				res.Accelerator = cnt
			} else {
				res.CPU = *cnt
			}
			inst.Spec.Resources = res

			_, err := w.ValidateCreate(context.Background(), inst)
			if c.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// TestInstanceWebhook_ValidateCreate_AcceleratedCPU pins the accelerated-CPU contract. A real
// accelerated InstanceType reports the three-view, not the CPU view, so its Status.CPU is zero —
// capping the CPU request against Status.CPU.OnceMaxRequest would reject every accelerated Instance
// (the real-cluster regression). Instead the CPU is bounded by unitResources.cpu × accelerator
// count: accepted at the cap (what defaulting sets), rejected above it.
func TestInstanceWebhook_ValidateCreate_AcceleratedCPU(t *testing.T) {
	const typeName = "gpustack-nvidia-a10g-linux-amd64"

	instType := &worker.InstanceType{
		ObjectMeta: meta.ObjectMeta{Name: typeName},
		Spec: workercore.InstanceTypeSpec{
			Acceleratable: true,
			UnitResources: workercore.InstanceTypeUnitResources{CPU: "2", RAM: "8Gi"},
			LocalStorage:  "64Gi",
		},
		Status: workercore.InstanceTypeStatus{
			// A real accelerated type reports the three-view; Status.CPU stays zero.
			Accelerator: workercore.InstanceTypeResource{OnceMaxRequest: resource.MustParse("4"), Capacity: resource.MustParse("4")},
		},
	}
	w := newInstanceWebhook(instType)

	cases := []struct {
		name    string
		cpu     string // request on a single-accelerator Instance; cap is unitCPU(2) × 1
		wantErr bool
	}{
		{name: "cpu at unitCPU x count accepted", cpu: "2"},
		{name: "cpu above unitCPU x count rejected", cpu: "3", wantErr: true},
	}
	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			inst := webhookInstance("a", typeName)
			inst.Spec.Resources = &workercore.InstanceResources{
				CPU:          resource.MustParse(c.cpu),
				RAM:          resource.MustParse("8Gi"),
				LocalStorage: resource.MustParse("20Gi"),
				Accelerator:  resource.NewQuantity(1, resource.DecimalSI),
			}
			_, err := w.ValidateCreate(context.Background(), inst)
			if c.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// TestInstanceWebhook_ValidateCreate_CPURejectionMessage pins what a rejected CPU request tells the
// administrator. A zero capacity is not a small limit: a drained pool keeps its ClusterQueue
// admitting, so it reports a healthy phase with a capacity of zero, and "exceeds the maximum" then
// describes a limit that was never the problem. That state names itself instead, and an ordinary
// refusal carries the capacity it was measured against, not the once-max request.
func TestInstanceWebhook_ValidateCreate_CPURejectionMessage(t *testing.T) {
	const typeName = "gpustack-generic-linux-amd64"

	cases := []struct {
		name     string
		capacity string // Status.CPU.Capacity
		onceMax  string // Status.CPU.OnceMaxRequest
		cpu      string // the Instance's CPU request
		wantMsg  string // "" means the request must be accepted
	}{
		{
			name: "drained pool names the absent capacity", capacity: "0", onceMax: "0", cpu: "1",
			wantMsg: "has no CPU capacity: no managed node currently backs it",
		},
		{
			name: "over the capacity carries the capacity", capacity: "48", onceMax: "16", cpu: "49",
			wantMsg: "exceeds the maximum CPU request 48 of instance type " + typeName,
		},
		{
			name: "within the capacity accepted", capacity: "48", onceMax: "16", cpu: "16",
		},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			instType := &worker.InstanceType{
				ObjectMeta: meta.ObjectMeta{Name: typeName},
				Spec: workercore.InstanceTypeSpec{
					UnitResources: workercore.InstanceTypeUnitResources{CPU: "1", RAM: "2Gi"},
					LocalStorage:  "64Gi",
				},
				Status: workercore.InstanceTypeStatus{
					CPU: workercore.InstanceTypeResource{
						Capacity:       resource.MustParse(c.capacity),
						OnceMaxRequest: resource.MustParse(c.onceMax),
					},
				},
			}
			inst := webhookInstance("a", typeName)
			inst.Spec.Resources = &workercore.InstanceResources{
				CPU:          resource.MustParse(c.cpu),
				RAM:          resource.MustParse("2Gi"),
				LocalStorage: resource.MustParse("10Gi"),
			}

			_, err := newInstanceWebhook(instType).ValidateCreate(context.Background(), inst)
			if c.wantMsg == "" {
				assert.NoError(t, err)
				return
			}
			assert.ErrorContains(t, err, c.wantMsg)
		})
	}
}

// TestInstanceWebhook_ValidateCreate_CPUOnASaturatedPool pins that the CPU ceiling of a
// non-accelerated type is the pool's capacity, not what is unrequested right now. Every core of this
// pool is requested, so its once-max request and remaining read zero; a request the pool can serve
// once a core is released is admitted and waits in its queue, while one larger than every core the
// pool has is still refused.
func TestInstanceWebhook_ValidateCreate_CPUOnASaturatedPool(t *testing.T) {
	const typeName = "gpustack-generic-linux-amd64"

	cases := []struct {
		name    string
		cpu     string
		wantErr bool
	}{
		{name: "one core accepted", cpu: "1"},
		{name: "every core of the pool accepted", cpu: "48"},
		{name: "more cores than the pool has rejected", cpu: "49", wantErr: true},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			instType := &worker.InstanceType{
				ObjectMeta: meta.ObjectMeta{Name: typeName},
				Spec: workercore.InstanceTypeSpec{
					UnitResources: workercore.InstanceTypeUnitResources{CPU: "1", RAM: "2Gi"},
					LocalStorage:  "64Gi",
				},
				Status: workercore.InstanceTypeStatus{
					CPU: workercore.InstanceTypeResource{
						OnceMaxRequest: resource.MustParse("0"),
						Remaining:      resource.MustParse("0"),
						Capacity:       resource.MustParse("48"),
					},
				},
			}
			inst := webhookInstance("a", typeName)
			inst.Spec.Resources = &workercore.InstanceResources{
				CPU:          resource.MustParse(c.cpu),
				RAM:          resource.MustParse("2Gi"),
				LocalStorage: resource.MustParse("10Gi"),
			}

			_, err := newInstanceWebhook(instType).ValidateCreate(context.Background(), inst)
			if c.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "exceeds the maximum CPU request 48")
				return
			}
			assert.NoError(t, err)
		})
	}
}

func TestInstanceWebhook_ValidateUpdate(t *testing.T) {
	cases := []struct {
		name string

		oldType, newType string
		oldStop, newStop bool
		phase            string // applied to both old and new status
		registerType     string // "" → no InstanceType registered

		wantErr bool
	}{
		{
			name:    "stopped allows type change",
			oldType: "old", newType: "new",
			oldStop: true, newStop: true,
			phase: workerctrl.InstancePhaseStopped,
		},
		{
			name:    "running forbids type change",
			oldType: "old", newType: "new",
			phase:   workerctrl.InstancePhaseReady,
			wantErr: true,
		},
		{
			name:    "start stopped requires existing type",
			oldType: "gone", newType: "gone",
			oldStop: true, newStop: false,
			phase:   workerctrl.InstancePhaseStopped,
			wantErr: true,
		},
		{
			name:    "start stopped with existing type allowed",
			oldType: "live", newType: "live",
			oldStop: true, newStop: false,
			phase:        workerctrl.InstancePhaseStopped,
			registerType: "live",
		},
		{
			name:    "stop starting allowed",
			oldType: "live", newType: "live",
			oldStop: false, newStop: true,
			phase: workerctrl.InstancePhaseStarting,
		},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			var objs []ctrlcli.Object
			if c.registerType != "" {
				objs = append(objs, &worker.InstanceType{ObjectMeta: meta.ObjectMeta{Name: c.registerType}})
			}
			w := newInstanceWebhook(objs...)

			old := webhookInstance("a", c.oldType)
			old.Spec.Stop = c.oldStop
			old.Status.Phase = c.phase
			neu := webhookInstance("a", c.newType)
			neu.Spec.Stop = c.newStop
			neu.Status.Phase = c.phase

			_, err := w.ValidateUpdate(context.Background(), old, neu)
			if c.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// admittingInstanceClient builds a fake client that passes every Instance spec update through
// InstanceWebhook.ValidateUpdate against the stored object, as the API server does. A status write
// goes to the status subresource, which the webhook does not match, so it is not validated.
func admittingInstanceClient(objs ...ctrlcli.Object) ctrlcli.Client {
	w := &InstanceWebhook{}
	cli := ctrlfake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithStatusSubresource(&workercore.Instance{}).
		WithObjects(objs...).
		WithInterceptorFuncs(interceptor.Funcs{
			Update: func(ctx context.Context, c ctrlcli.WithWatch, obj ctrlcli.Object,
				opts ...ctrlcli.UpdateOption,
			) error {
				inst, ok := obj.(*workercore.Instance)
				if !ok {
					return c.Update(ctx, obj, opts...)
				}
				old := &workercore.Instance{}
				if err := c.Get(ctx, ctrlcli.ObjectKeyFromObject(inst), old); err != nil {
					return err
				}
				if _, err := w.ValidateUpdate(ctx, old, inst); err != nil {
					return err
				}
				return c.Update(ctx, obj, opts...)
			},
		}).
		Build()
	w.Client, w.APIReader = cli, cli
	return cli
}

// startingInstanceUnderDrain returns an Instance whose Pod exists but is not ready, so the Instance
// reports Starting, together with its InstanceType and a HoldAndDrain ClusterQueue backing it.
func startingInstanceUnderDrain(typeName string) []ctrlcli.Object {
	inst := webhookInstance("inst", typeName)
	inst.Status.Phase = workerctrl.InstancePhaseStarting
	return []ctrlcli.Object{
		inst,
		&core.Pod{ObjectMeta: meta.ObjectMeta{
			Namespace: "default", Name: "inst",
			OwnerReferences: []meta.OwnerReference{{
				APIVersion: "worker.gpustack.ai/v1alpha1",
				Kind:       "Instance",
				Name:       "inst",
				Controller: ptr.To(true),
			}},
		}},
		&worker.InstanceType{ObjectMeta: meta.ObjectMeta{Name: typeName}},
		&kueue.ClusterQueue{
			ObjectMeta: meta.ObjectMeta{Name: typeName},
			Spec:       kueue.ClusterQueueSpec{StopPolicy: ptr.To(kueue.HoldAndDrain)},
		},
	}
}

func reconcileInstanceThroughWebhook(cli ctrlcli.Client, key ctrlcli.ObjectKey) error {
	r := &workerctrl.InstanceReconciler{Client: cli, APIReader: cli}
	_, err := r.Reconcile(context.Background(), ctrlreconcile.Request{NamespacedName: key})
	return err
}

func assertInstanceStopped(t *testing.T, cli ctrlcli.Client, key ctrlcli.ObjectKey) {
	t.Helper()
	err := cli.Get(context.Background(), key, &core.Pod{})
	assert.True(t, kerrors.IsNotFound(err), "the Pod is deleted and not recreated, got %v", err)
	got := &workercore.Instance{}
	require.NoError(t, cli.Get(context.Background(), key, got))
	assert.True(t, got.Spec.Stop, "Spec.Stop")
	assert.Equal(t, workerctrl.InstancePhaseStopped, got.Status.Phase, "Status.Phase")
}

// TestInstanceWebhook_AdmitsTheDrainStopOfAStartingInstance runs the Instance controller against
// this webhook. A Pod that is pulling its image, failing its readiness probe, or crash-looping keeps
// the Instance Starting for as long as a drain lasts, so the controller's stop must be admitted in
// that phase. Once spec.stop is written the Instance stays stopped after the queue leaves
// HoldAndDrain: its Pod is deleted and not recreated.
func TestInstanceWebhook_AdmitsTheDrainStopOfAStartingInstance(t *testing.T) {
	const typeName = "draining-type"
	key := ctrlcli.ObjectKey{Namespace: "default", Name: "inst"}
	cli := admittingInstanceClient(startingInstanceUnderDrain(typeName)...)

	require.NoError(t, reconcileInstanceThroughWebhook(cli, key), "the drain stop is admitted")
	got := &workercore.Instance{}
	require.NoError(t, cli.Get(context.Background(), key, got))
	require.True(t, got.Spec.Stop, "the stop is persisted in the spec")

	// The drain ends, and with it the signal the stop was taken on.
	cq := &kueue.ClusterQueue{}
	require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKey{Name: typeName}, cq))
	cq.Spec.StopPolicy = ptr.To(kueue.None)
	require.NoError(t, cli.Update(context.Background(), cq))

	for range 3 {
		require.NoError(t, reconcileInstanceThroughWebhook(cli, key))
	}
	assertInstanceStopped(t, cli, key)
}

// TestInstanceWebhook_AdmitsAUserStopOfACrashLoopingInstance runs a user's stop through this webhook
// and the Instance controller. A crash-looping Pod summarizes to Starting and stays there for as long
// as it keeps crashing, so a stop refused in that phase would leave the user no way to stop the
// Instance. The stop is admitted, and the controller deletes the Pod and marks the Instance Stopped.
func TestInstanceWebhook_AdmitsAUserStopOfACrashLoopingInstance(t *testing.T) {
	const typeName = "active-type"
	key := ctrlcli.ObjectKey{Namespace: "default", Name: "inst"}
	cli := admittingInstanceClient(
		webhookInstance("inst", typeName),
		&core.Pod{
			ObjectMeta: meta.ObjectMeta{
				Namespace: "default", Name: "inst",
				OwnerReferences: []meta.OwnerReference{{
					APIVersion: "worker.gpustack.ai/v1alpha1",
					Kind:       "Instance",
					Name:       "inst",
					Controller: ptr.To(true),
				}},
			},
			Spec: core.PodSpec{NodeName: "node-1"},
			Status: core.PodStatus{
				Phase: core.PodRunning,
				Conditions: []core.PodCondition{
					{Type: core.PodScheduled, Status: core.ConditionTrue},
					{Type: core.PodInitialized, Status: core.ConditionTrue},
					{Type: core.PodReady, Status: core.ConditionFalse, Reason: "ContainersNotReady"},
				},
				ContainerStatuses: []core.ContainerStatus{{
					Name: "main",
					State: core.ContainerState{Waiting: &core.ContainerStateWaiting{
						Reason:  "CrashLoopBackOff",
						Message: "back-off 10s restarting failed container",
					}},
				}},
			},
		},
		&core.Node{ObjectMeta: meta.ObjectMeta{Name: "node-1"}},
		&worker.InstanceType{ObjectMeta: meta.ObjectMeta{Name: typeName}},
		&kueue.ClusterQueue{ObjectMeta: meta.ObjectMeta{Name: typeName}},
	)

	require.NoError(t, reconcileInstanceThroughWebhook(cli, key))
	got := &workercore.Instance{}
	require.NoError(t, cli.Get(context.Background(), key, got))
	require.Equal(t, workerctrl.InstancePhaseStarting, got.Status.Phase,
		"a crash-looping Pod summarizes to Starting")

	got.Spec.Stop = true
	require.NoError(t, cli.Update(context.Background(), got), "the user's stop is admitted")

	for range 3 {
		require.NoError(t, reconcileInstanceThroughWebhook(cli, key))
	}
	assertInstanceStopped(t, cli, key)
}

// TestInstanceWebhook_ValidateUpdate_StartRevalidatesResources pins that starting a stopped
// Instance re-validates the resources that will take effect with the SAME checks as create — not
// just the upper caps. A stopped Instance's resources are mutable (the immutability guard is
// skipped while stopped), so without this a request create would reject (CPU over the non-accel
// cap, a negative quantity, an out-of-range slice percentage) could be slipped in while stopped
// and then started.
func TestInstanceWebhook_ValidateUpdate_StartRevalidatesResources(t *testing.T) {
	const genType = "gpustack-generic-linux-amd64"
	const sliceType = "gpustack-nvidia-a10g-linux-amd64"

	generic := &worker.InstanceType{
		ObjectMeta: meta.ObjectMeta{Name: genType},
		Spec: workercore.InstanceTypeSpec{
			UnitResources: workercore.InstanceTypeUnitResources{CPU: "1", RAM: "2Gi"},
			LocalStorage:  "64Gi",
		},
		Status: workercore.InstanceTypeStatus{
			CPU: workercore.InstanceTypeResource{OnceMaxRequest: resource.MustParse("48"), Capacity: resource.MustParse("48")},
		},
	}
	sliceable := &worker.InstanceType{
		ObjectMeta: meta.ObjectMeta{Name: sliceType},
		Spec: workercore.InstanceTypeSpec{
			Acceleratable: true,
			UnitResources: workercore.InstanceTypeUnitResources{CPU: "2", RAM: "8Gi"},
			LocalStorage:  "64Gi",
		},
		Status: workercore.InstanceTypeStatus{
			Detail:      sliceableDetail,
			Accelerator: workercore.InstanceTypeResource{OnceMaxRequest: resource.MustParse("1"), Capacity: resource.MustParse("1")},
		},
	}

	cases := []struct {
		name     string
		instType string
		res      *workercore.InstanceResources
		wantErr  bool
	}{
		{
			name:     "start within caps allowed",
			instType: genType,
			res: &workercore.InstanceResources{
				CPU: resource.MustParse("1"), RAM: resource.MustParse("2Gi"), LocalStorage: resource.MustParse("10Gi"),
			},
		},
		{
			name:     "start with non-accel cpu over cap rejected",
			instType: genType,
			res: &workercore.InstanceResources{
				CPU: resource.MustParse("999"), RAM: resource.MustParse("2Gi"), LocalStorage: resource.MustParse("10Gi"),
			},
			wantErr: true,
		},
		{
			name:     "start with negative ram rejected",
			instType: genType,
			res: &workercore.InstanceResources{
				CPU: resource.MustParse("1"), RAM: resource.MustParse("-2Gi"), LocalStorage: resource.MustParse("10Gi"),
			},
			wantErr: true,
		},
		{
			name:     "start with out-of-range slice percentage rejected",
			instType: sliceType,
			res: &workercore.InstanceResources{
				Accelerator:                       resource.NewQuantity(1, resource.DecimalSI),
				AcceleratorSlicedMemoryPercentage: 200,
				AcceleratorSlicedCoresPercentage:  200,
			},
			wantErr: true,
		},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			w := newInstanceWebhook(generic, sliceable)

			old := webhookInstance("a", c.instType)
			old.Spec.Stop = true
			old.Status.Phase = workerctrl.InstancePhaseStopped
			neu := webhookInstance("a", c.instType)
			neu.Spec.Stop = false
			neu.Status.Phase = workerctrl.InstancePhaseStopped
			neu.Spec.Resources = c.res

			_, err := w.ValidateUpdate(context.Background(), old, neu)
			if c.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

func TestInstanceWebhook_Default(t *testing.T) {
	cases := []struct {
		name string

		stop  bool
		phase string

		wantErr bool
	}{
		{
			// Fresh (Phase "", not stopped) → the type must exist.
			name:    "fresh requires type",
			wantErr: true,
		},
		{
			name: "stopped skips type",
			stop: true,
		},
		{
			name:    "running update skips type",
			phase:   workerctrl.InstancePhaseReady,
			wantErr: true,
		},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			w := newInstanceWebhook()
			inst := webhookInstance("a", "missing")
			if c.stop {
				inst.Spec.Stop = true
			}
			inst.Status.Phase = c.phase

			err := w.Default(context.Background(), inst)
			if c.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// TestInstanceWebhook_Default_SlicedPercentages verifies the webhook copies a
// lone memory/compute percentage to the other so they default to an equal share.
func TestInstanceWebhook_Default_SlicedPercentages(t *testing.T) {
	// Default reads a setting through the loopback client; point it at an empty
	// fake cluster (configured once) so the setting falls back to its default.
	system.LoopbackCtrlClient.Configure(ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).Build())

	const typeName = "sliced-8s"

	cases := []struct {
		name                     string
		memPct, coresPct         int32
		wantMemPct, wantCoresPct int32
	}{
		{name: "memory copied to cores", memPct: 20, coresPct: 0, wantMemPct: 20, wantCoresPct: 20},
		{name: "cores copied to memory", memPct: 0, coresPct: 30, wantMemPct: 30, wantCoresPct: 30},
		{name: "both set left unchanged", memPct: 20, coresPct: 40, wantMemPct: 20, wantCoresPct: 40},
		{name: "both zero left unchanged", memPct: 0, coresPct: 0, wantMemPct: 0, wantCoresPct: 0},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			instType := &worker.InstanceType{
				ObjectMeta: meta.ObjectMeta{Name: typeName},
				Spec: workercore.InstanceTypeSpec{
					Acceleratable: true,
					UnitResources: workercore.InstanceTypeUnitResources{CPU: "1", RAM: "2Gi"},
				},
				Status: workercore.InstanceTypeStatus{Detail: sliceableDetail},
			}
			w := newInstanceWebhook(instType)

			inst := webhookInstance("a", typeName)
			acc := resource.MustParse("1")
			inst.Spec.Resources = &workercore.InstanceResources{
				Accelerator:                       &acc,
				AcceleratorSlicedMemoryPercentage: c.memPct,
				AcceleratorSlicedCoresPercentage:  c.coresPct,
			}

			err := w.Default(context.Background(), inst)
			assert.NoError(t, err)
			assert.Equal(t, c.wantMemPct, inst.Spec.Resources.AcceleratorSlicedMemoryPercentage, "memory percentage")
			assert.Equal(t, c.wantCoresPct, inst.Spec.Resources.AcceleratorSlicedCoresPercentage, "cores percentage")
		})
	}
}

// TestInstanceWebhook_Default_SlicedUnitScaling pins that on a sliceable InstanceType the
// defaulted CPU/RAM are both sized by the memory slice percentage of ONE card's unit resources
// (the fraction of the card actually reserved; the compute percentage throttles GPU cores only,
// not host resources), flooring fractions and never dropping below one, while a zero (no-slice)
// percentage takes the whole card's unit.
func TestInstanceWebhook_Default_SlicedUnitScaling(t *testing.T) {
	// Default reads the overcommit setting through the loopback client; point it at an empty
	// fake cluster so it falls back to its default (which recomputes CPU/RAM regardless).
	system.LoopbackCtrlClient.Configure(ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).Build())

	const typeName = "sliced-a10g"
	const unitCPU = "16"
	const unitRAM = "40Gi"

	cases := []struct {
		name             string
		memPct, coresPct int32
		wantCPU          int64 // cores
		wantRAMGi        int64
	}{
		{name: "half slice", memPct: 50, coresPct: 50, wantCPU: 8, wantRAMGi: 20},
		{name: "quarter slice", memPct: 25, coresPct: 25, wantCPU: 4, wantRAMGi: 10},
		{name: "cores rounds down", memPct: 20, coresPct: 20, wantCPU: 3, wantRAMGi: 8},
		{name: "compute share ignored for host cpu", memPct: 20, coresPct: 50, wantCPU: 3, wantRAMGi: 8},
		{name: "tiny slice floors cpu to one", memPct: 5, coresPct: 5, wantCPU: 1, wantRAMGi: 2},
		{name: "no slice takes the whole card", memPct: 0, coresPct: 0, wantCPU: 16, wantRAMGi: 40},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			instType := &worker.InstanceType{
				ObjectMeta: meta.ObjectMeta{Name: typeName},
				Spec: workercore.InstanceTypeSpec{
					Acceleratable: true,
					UnitResources: workercore.InstanceTypeUnitResources{CPU: unitCPU, RAM: unitRAM},
				},
				Status: workercore.InstanceTypeStatus{Detail: sliceableDetail},
			}
			w := newInstanceWebhook(instType)

			inst := webhookInstance("a", typeName)
			inst.Spec.Resources = &workercore.InstanceResources{
				AcceleratorSlicedMemoryPercentage: c.memPct,
				AcceleratorSlicedCoresPercentage:  c.coresPct,
			}

			err := w.Default(context.Background(), inst)
			assert.NoError(t, err)
			assert.Equal(t, int64(1), inst.Spec.Resources.Accelerator.Value(), "accelerator defaults to 1")
			assert.Equal(t, c.wantCPU, inst.Spec.Resources.CPU.Value(), "cpu cores")
			assert.Equal(t, c.wantRAMGi<<30, inst.Spec.Resources.RAM.Value(), "ram bytes")
		})
	}
}

// TestInstanceWebhook_Default_SlicedZeroAccelerator pins that a sliced request (a non-zero slice
// percentage) whose accelerator count is explicitly zero is defaulted to one card, so it is not
// rejected by validation for not being exactly 1 — a slice is a fraction of ONE card.
func TestInstanceWebhook_Default_SlicedZeroAccelerator(t *testing.T) {
	// Default reads the overcommit setting through the loopback client; point it at an empty
	// fake cluster so it falls back to its default.
	system.LoopbackCtrlClient.Configure(ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).Build())

	const typeName = "sliced-a10g"
	instType := &worker.InstanceType{
		ObjectMeta: meta.ObjectMeta{Name: typeName},
		Spec: workercore.InstanceTypeSpec{
			Acceleratable: true,
			UnitResources: workercore.InstanceTypeUnitResources{CPU: "16", RAM: "40Gi"},
		},
		Status: workercore.InstanceTypeStatus{Detail: sliceableDetail},
	}
	w := newInstanceWebhook(instType)

	inst := webhookInstance("a", typeName)
	zero := resource.MustParse("0")
	inst.Spec.Resources = &workercore.InstanceResources{
		Accelerator:                       &zero,
		AcceleratorSlicedMemoryPercentage: 50,
	}

	err := w.Default(context.Background(), inst)
	assert.NoError(t, err)
	assert.Equal(t, int64(1), inst.Spec.Resources.Accelerator.Value(), "explicit zero accelerator defaults to 1")
}

// TestInstanceWebhook_ValidateCreate_SlicedAccelerator pins that a sliced request (a non-zero
// slice percentage) on a sliceable InstanceType must be a single card: the accelerator count
// must be exactly 1 (the slice is expressed through the memory/compute percentages, not the
// card count). Whole-card (zero-percentage) requests are covered by
// TestInstanceWebhook_ValidateCreate_WholeCardOnLogicallySliceable.
func TestInstanceWebhook_ValidateCreate_SlicedAccelerator(t *testing.T) {
	const typeName = "sliced-8s"

	cases := []struct {
		name    string
		acc     string // "" → accelerator left unset
		wantErr bool
	}{
		{name: "one accepted", acc: "1"},
		{name: "two rejected", acc: "2", wantErr: true},
		{name: "zero rejected", acc: "0", wantErr: true},
		{name: "fractional rejected", acc: "1m", wantErr: true}, // Value() rounds "1m" up to 1
		{name: "unset rejected", acc: "", wantErr: true},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			instType := &worker.InstanceType{
				ObjectMeta: meta.ObjectMeta{Name: typeName},
				Spec: workercore.InstanceTypeSpec{
					Acceleratable: true,
				},
				Status: workercore.InstanceTypeStatus{
					Detail:      sliceableDetail,
					Accelerator: workercore.InstanceTypeResource{OnceMaxRequest: resource.MustParse("4"), Capacity: resource.MustParse("4")},
				},
			}
			w := newInstanceWebhook(instType)

			inst := webhookInstance("a", typeName)
			res := &workercore.InstanceResources{
				AcceleratorSlicedMemoryPercentage: 50,
				AcceleratorSlicedCoresPercentage:  50,
			}
			if c.acc != "" {
				q := resource.MustParse(c.acc)
				res.Accelerator = &q
			}
			inst.Spec.Resources = res

			_, err := w.ValidateCreate(context.Background(), inst)
			if c.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// TestInstanceWebhook_ValidateCreate_WholeCardOnLogicallySliceable pins that a whole-card request (both
// slice percentages zero) on a sliceable InstanceType is treated as an exclusive request: it
// may span multiple cards up to the InstanceType's whole-card OnceMaxRequest, unlike a sliced
// request which is pinned to one card.
func TestInstanceWebhook_ValidateCreate_WholeCardOnLogicallySliceable(t *testing.T) {
	const typeName = "sliced-8s"

	cases := []struct {
		name    string
		acc     string
		wantErr bool
	}{
		{name: "single card accepted", acc: "1"},
		{name: "multi card accepted", acc: "3"},
		{name: "at max accepted", acc: "4"},
		{name: "above max rejected", acc: "5", wantErr: true},
		{name: "negative rejected", acc: "-1", wantErr: true},
		{name: "fractional rejected", acc: "1m", wantErr: true}, // extended resources must be whole cards
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			instType := &worker.InstanceType{
				ObjectMeta: meta.ObjectMeta{Name: typeName},
				Spec: workercore.InstanceTypeSpec{
					Acceleratable: true,
				},
				Status: workercore.InstanceTypeStatus{
					Detail:      sliceableDetail,
					Accelerator: workercore.InstanceTypeResource{OnceMaxRequest: resource.MustParse("4"), Capacity: resource.MustParse("4")},
				},
			}
			w := newInstanceWebhook(instType)

			inst := webhookInstance("a", typeName)
			q := resource.MustParse(c.acc)
			// No slice percentages → a whole-card (exclusive) request.
			inst.Spec.Resources = &workercore.InstanceResources{Accelerator: &q}

			_, err := w.ValidateCreate(context.Background(), inst)
			if c.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// TestInstanceWebhook_ValidateCreate_WholeCardOnASaturatedPool pins that the whole-card ceiling is the
// pool's capacity, not what is free right now. Every card of this pool is held, so its free view reads
// zero; a request the pool can serve once a card is released is admitted and waits in its queue,
// while one larger than every card the pool has is still refused.
func TestInstanceWebhook_ValidateCreate_WholeCardOnASaturatedPool(t *testing.T) {
	const typeName = "t4-2x"

	cases := []struct {
		name    string
		acc     string
		wantErr bool
	}{
		{name: "one card accepted", acc: "1"},
		{name: "every card of the pool accepted", acc: "2"},
		{name: "more cards than the pool has rejected", acc: "3", wantErr: true},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			instType := &worker.InstanceType{
				ObjectMeta: meta.ObjectMeta{Name: typeName},
				Spec:       workercore.InstanceTypeSpec{Acceleratable: true},
				Status: workercore.InstanceTypeStatus{
					Detail: workercore.InstanceTypeDetail{Manufacturer: "nvidia"},
					Accelerator: workercore.InstanceTypeResource{
						OnceMaxRequest: resource.MustParse("0"),
						Remaining:      resource.MustParse("0"),
						Capacity:       resource.MustParse("2"),
					},
				},
			}
			w := newInstanceWebhook(instType)

			inst := webhookInstance("a", typeName)
			q := resource.MustParse(c.acc)
			inst.Spec.Resources = &workercore.InstanceResources{Accelerator: &q}

			_, err := w.ValidateCreate(context.Background(), inst)
			if c.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "exceeds the maximum accelerator request")
				return
			}
			assert.NoError(t, err)
		})
	}
}

// TestInstanceWebhook_Default_WholeCardScaling pins that a whole-card request (zero slice
// percentages) on a sliceable InstanceType scales the unit CPU/RAM by the accelerator count,
// like a non-sliceable type — not by a single card's slice fraction.
func TestInstanceWebhook_Default_WholeCardScaling(t *testing.T) {
	// Default reads the overcommit setting through the loopback client; point it at an empty
	// fake cluster so it falls back to its default (which recomputes CPU/RAM regardless).
	system.LoopbackCtrlClient.Configure(ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).Build())

	const typeName = "sliced-a10g"
	instType := &worker.InstanceType{
		ObjectMeta: meta.ObjectMeta{Name: typeName},
		Spec: workercore.InstanceTypeSpec{
			Acceleratable: true,
			UnitResources: workercore.InstanceTypeUnitResources{CPU: "16", RAM: "40Gi"},
		},
		Status: workercore.InstanceTypeStatus{Detail: sliceableDetail},
	}
	w := newInstanceWebhook(instType)

	inst := webhookInstance("a", typeName)
	acc := resource.MustParse("3")
	inst.Spec.Resources = &workercore.InstanceResources{Accelerator: &acc}

	err := w.Default(context.Background(), inst)
	assert.NoError(t, err)
	assert.Equal(t, int64(48), inst.Spec.Resources.CPU.Value(), "cpu scales by card count")
	assert.Equal(t, int64(120)<<30, inst.Spec.Resources.RAM.Value(), "ram scales by card count")
}

// TestInstanceWebhook_SlicedRequestNotReadyRejected pins the R3-High fail-safe: a slice request (a
// non-zero slice percentage) on an accelerated InstanceType whose Status.Detail is not yet computed
// is rejected as retryable, never silently sized or validated as a whole-card request. Both the
// mutating Default (which would otherwise fall through to whole-card CPU/RAM scaling) and the
// validating path must reject it.
func TestInstanceWebhook_SlicedRequestNotReadyRejected(t *testing.T) {
	// Default reads the overcommit setting through the loopback client; point it at an empty fake
	// cluster so it falls back to its default.
	system.LoopbackCtrlClient.Configure(ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).Build())

	const typeName = "sliced-not-ready"
	// Accelerated, but Status.Detail is empty — the reconciler has not computed it yet.
	instType := &worker.InstanceType{
		ObjectMeta: meta.ObjectMeta{Name: typeName},
		Spec: workercore.InstanceTypeSpec{
			Acceleratable: true,
			UnitResources: workercore.InstanceTypeUnitResources{CPU: "16", RAM: "40Gi"},
		},
	}
	w := newInstanceWebhook(instType)

	newSliceInstance := func() *workercore.Instance {
		inst := webhookInstance("a", typeName)
		acc := resource.MustParse("1")
		inst.Spec.Resources = &workercore.InstanceResources{
			Accelerator:                       &acc,
			AcceleratorSlicedMemoryPercentage: 50,
		}
		return inst
	}

	// Default must reject with a transient (retryable) error, not fall through to whole-card sizing.
	derr := w.Default(context.Background(), newSliceInstance())
	require.Error(t, derr, "Default must reject a slice request while Detail is not ready")
	assert.True(t, kerrors.IsInternalError(derr),
		"Default rejection is a transient (retryable) error, not a permanent Invalid")

	// ValidateCreate must reject with a transient error, not treat it as a whole-card request.
	_, cerr := w.ValidateCreate(context.Background(), newSliceInstance())
	require.Error(t, cerr, "ValidateCreate must reject a slice request while Detail is not ready")
	assert.True(t, kerrors.IsInternalError(cerr),
		"ValidateCreate rejection is a transient (retryable) error, not a permanent Invalid")

	// ValidateUpdate on the start (resume) path likewise rejects with a transient error.
	old := newSliceInstance()
	old.Spec.Stop = true
	old.Status.Phase = workerctrl.InstancePhaseStopped
	neu := newSliceInstance()
	neu.Spec.Stop = false
	neu.Status.Phase = workerctrl.InstancePhaseStopped
	_, uerr := w.ValidateUpdate(context.Background(), old, neu)
	require.Error(t, uerr, "ValidateUpdate start must reject a slice request while Detail is not ready")
	assert.True(t, kerrors.IsInternalError(uerr),
		"ValidateUpdate start rejection is a transient (retryable) error, not a permanent Invalid")

	// A negative slice percentage is still a slice request: the readiness gate keys on a
	// non-zero (not merely positive) percentage, so it is rejected as retryable rather than
	// falling through to whole-card sizing while Detail is not ready.
	negInst := webhookInstance("a", typeName)
	negAcc := resource.MustParse("1")
	negInst.Spec.Resources = &workercore.InstanceResources{
		Accelerator:                       &negAcc,
		AcceleratorSlicedMemoryPercentage: -1,
	}
	nerr := w.Default(context.Background(), negInst)
	require.Error(t, nerr, "Default must reject a negative slice percentage while Detail is not ready")
	assert.True(t, kerrors.IsInternalError(nerr),
		"negative-percentage rejection is a transient (retryable) error, not a whole-card fallthrough")
}

// TestInstanceWebhook_ValidateCreate_PartitionedProfile pins the Instance-side hardware
// partition request: the profile must be one the fronting pool offers, it is mutually exclusive
// with the two logical slice percentages, and — like a logical slice — it is always exactly one
// card. A manufacturer with no hardware partitioning offers no profile at all, so any profile
// against it is rejected rather than shaped into an empty resource key.
func TestInstanceWebhook_ValidateCreate_PartitionedProfile(t *testing.T) {
	const typeName = "partitioned-h100"

	cases := []struct {
		name             string
		manufacturer     string // "" → the fixture's own (nvidia)
		logicalOnly      bool   // swap the pool for one whose cards only slice logically
		profile          string
		acc              string // "" → accelerator left unset
		memPct, coresPct int32

		wantErr     bool
		wantMessage string // substring the rejection must carry
	}{
		{name: "offered profile accepted", profile: "3g.40gb", acc: "1"},
		{name: "other offered profile accepted", profile: "2g.20gb", acc: "1"},
		{
			// A pool that CAN partition but not into this profile: the offered set is the useful
			// answer, and it is what distinguishes this from the capability rejection below.
			name: "unknown profile rejected with the offered set", profile: "7g.80gb", acc: "1",
			wantErr: true, wantMessage: "2g.20gb 3g.40gb",
		},
		{
			// A pool that cannot partition at all: without the capability guard this fell through
			// to "offered: []", which reads as a mistyped profile rather than a pool that does
			// not partition.
			name:        "partition request against an all-logical pool names the missing capability",
			logicalOnly: true, profile: "3g.40gb", acc: "1",
			wantErr: true, wantMessage: "does not offer hardware partitioning",
		},
		{
			name: "profile with memory percentage rejected", profile: "3g.40gb", acc: "1", memPct: 50,
			wantErr: true, wantMessage: "mutually exclusive",
		},
		{
			name: "profile with cores percentage rejected", profile: "3g.40gb", acc: "1", coresPct: 50,
			wantErr: true, wantMessage: "mutually exclusive",
		},
		{
			name: "two cards rejected", profile: "3g.40gb", acc: "2",
			wantErr: true, wantMessage: "exactly 1",
		},
		{
			name: "fractional card rejected", profile: "3g.40gb", acc: "1m",
			wantErr: true, wantMessage: "exactly 1",
		},
		{
			name:         "manufacturer without hardware partitioning rejected",
			manufacturer: "ascend", profile: "3g.40gb", acc: "1",
			wantErr: true, wantMessage: "does not support hardware partitioning",
		},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			instType := partitionedInstanceType(typeName)
			if c.manufacturer != "" {
				instType.Status.Detail.Manufacturer = c.manufacturer
			}
			if c.logicalOnly {
				instType.Status.Detail = sliceableDetail
				instType.Status.AcceleratorPartitioned = workercore.InstanceTypePartitionedResource{}
			}
			w := newInstanceWebhook(instType)

			inst := webhookInstance("a", typeName)
			res := &workercore.InstanceResources{
				AcceleratorPartitionedProfile:     c.profile,
				AcceleratorSlicedMemoryPercentage: c.memPct,
				AcceleratorSlicedCoresPercentage:  c.coresPct,
			}
			if c.acc != "" {
				q := resource.MustParse(c.acc)
				res.Accelerator = &q
			}
			inst.Spec.Resources = res

			_, err := w.ValidateCreate(context.Background(), inst)
			if !c.wantErr {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), c.wantMessage)
		})
	}
}

// TestInstanceWebhook_ValidateCreate_PoolCannotServe pins that a request a pool structurally
// cannot serve is rejected at admission rather than admitted into a permanent Pending. An
// all-partitioned pool has no unpartitioned card, so it serves neither a whole-card (exclusive)
// nor a logical-slice request; the same requests are accepted on a logically sliceable pool.
func TestInstanceWebhook_ValidateCreate_PoolCannotServe(t *testing.T) {
	const partType = "partitioned-h100"
	const sliceType = "sliced-a10g"

	sliceable := &worker.InstanceType{
		ObjectMeta: meta.ObjectMeta{Name: sliceType},
		Spec: workercore.InstanceTypeSpec{
			Acceleratable: true,
			UnitResources: workercore.InstanceTypeUnitResources{CPU: "16", RAM: "40Gi"},
		},
		Status: workercore.InstanceTypeStatus{
			Detail:            sliceableDetail,
			Accelerator:       workercore.InstanceTypeResource{OnceMaxRequest: resource.MustParse("4"), Capacity: resource.MustParse("4")},
			AcceleratorSliced: workercore.InstanceTypeResource{OnceMaxRequest: resource.MustParse("100"), Capacity: resource.MustParse("400")},
		},
	}

	cases := []struct {
		name             string
		instType         string
		cards            string
		memPct, coresPct int32

		wantErr     bool
		wantMessage string
	}{
		{name: "exclusive on a logically sliceable pool accepted", instType: sliceType},
		{name: "logical slice on a logically sliceable pool accepted", instType: sliceType, memPct: 50, coresPct: 50},
		{
			// Its whole-card Capacity is zero — the view counts unpartitioned cards
			// and it has none — so the generic cap check rejects the claim.
			name: "exclusive on an all-partitioned pool rejected", instType: partType,
			wantErr: true, wantMessage: "exceeds the maximum accelerator request",
		},
		{
			name: "logical slice on an all-partitioned pool rejected", instType: partType, memPct: 50, coresPct: 50,
			wantErr: true, wantMessage: "does not offer logical slicing",
		},
		{
			// A zero-card request asks for no accelerator at all and the controller emits no
			// extended resource for it, so every pool serves it — the structural rejection
			// applies to a positive claim only.
			name: "a zero-card request on an all-partitioned pool accepted", instType: partType, cards: "0",
		},
		{
			// The pool check must not mask a malformed request: a negative claim reads as
			// negative, whichever pool it lands on.
			name: "a negative request on an all-partitioned pool reads as negative", instType: partType, cards: "-1",
			wantErr: true, wantMessage: "cannot be negative",
		},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			w := newInstanceWebhook(sliceable, partitionedInstanceType(partType))

			inst := webhookInstance("a", c.instType)
			cards := c.cards
			if cards == "" {
				cards = "1"
			}
			acc := resource.MustParse(cards)
			inst.Spec.Resources = &workercore.InstanceResources{
				Accelerator:                       &acc,
				AcceleratorSlicedMemoryPercentage: c.memPct,
				AcceleratorSlicedCoresPercentage:  c.coresPct,
			}

			_, err := w.ValidateCreate(context.Background(), inst)
			if !c.wantErr {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), c.wantMessage)
		})
	}
}

// TestInstanceWebhook_Default_PartitionedProfile pins the mutating side of a partition request:
// the card count is pinned to one (a partition is one instance on one card) and the host CPU/RAM
// are sized by the profile's share of a card's VRAM — the same VRAM-anchored fraction the logical
// slice path uses — instead of a whole card's unit resources.
func TestInstanceWebhook_Default_PartitionedProfile(t *testing.T) {
	// Default reads the overcommit setting through the loopback client; point it at an empty
	// fake cluster so it falls back to its default.
	system.LoopbackCtrlClient.Configure(ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).Build())

	const typeName = "partitioned-h100"

	cases := []struct {
		name      string
		profile   string
		acc       string // "" → accelerator left unset
		wantCPU   int64  // cores, from unitCPU 16
		wantRAMGi int64  // from unitRAM 40Gi
	}{
		{name: "half card profile", profile: "3g.40gb", acc: "1", wantCPU: 8, wantRAMGi: 20},
		{name: "quarter card profile", profile: "2g.20gb", acc: "1", wantCPU: 4, wantRAMGi: 10},
		{name: "absent card count defaults to one", profile: "3g.40gb", wantCPU: 8, wantRAMGi: 20},
		{name: "explicit zero card count defaults to one", profile: "3g.40gb", acc: "0", wantCPU: 8, wantRAMGi: 20},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			w := newInstanceWebhook(partitionedInstanceType(typeName))

			inst := webhookInstance("a", typeName)
			res := &workercore.InstanceResources{AcceleratorPartitionedProfile: c.profile}
			if c.acc != "" {
				q := resource.MustParse(c.acc)
				res.Accelerator = &q
			}
			inst.Spec.Resources = res

			err := w.Default(context.Background(), inst)
			require.NoError(t, err)
			assert.Equal(t, int64(1), inst.Spec.Resources.Accelerator.Value(), "a partition is one card")
			assert.Equal(t, c.wantCPU, inst.Spec.Resources.CPU.Value(), "cpu cores")
			assert.Equal(t, c.wantRAMGi<<30, inst.Spec.Resources.RAM.Value(), "ram bytes")
		})
	}
}

// TestInstanceWebhook_PartitionRequestNotReadyRejected pins that a partition request against an
// InstanceType whose accelerator Detail is not computed yet is rejected as retryable — the profile
// inventory it is validated against lives in that Detail, so an empty one must not read as "the
// pool does not offer this profile", which would be a permanent rejection of a valid request.
func TestInstanceWebhook_PartitionRequestNotReadyRejected(t *testing.T) {
	system.LoopbackCtrlClient.Configure(ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).Build())

	const typeName = "partitioned-not-ready"
	instType := &worker.InstanceType{
		ObjectMeta: meta.ObjectMeta{Name: typeName},
		Spec: workercore.InstanceTypeSpec{
			Acceleratable: true,
			UnitResources: workercore.InstanceTypeUnitResources{CPU: "16", RAM: "40Gi"},
		},
	}
	w := newInstanceWebhook(instType)

	newPartitionInstance := func() *workercore.Instance {
		inst := webhookInstance("a", typeName)
		acc := resource.MustParse("1")
		inst.Spec.Resources = &workercore.InstanceResources{
			Accelerator:                   &acc,
			AcceleratorPartitionedProfile: "3g.40gb",
		}
		return inst
	}

	derr := w.Default(context.Background(), newPartitionInstance())
	require.Error(t, derr, "Default must reject a partition request while Detail is not ready")
	assert.True(t, kerrors.IsInternalError(derr),
		"Default rejection is a transient (retryable) error, not a permanent Invalid")

	_, cerr := w.ValidateCreate(context.Background(), newPartitionInstance())
	require.Error(t, cerr, "ValidateCreate must reject a partition request while Detail is not ready")
	assert.True(t, kerrors.IsInternalError(cerr),
		"ValidateCreate rejection is a transient (retryable) error, not a permanent Invalid")
}

// TestInstanceWebhook_Default_PartitionProfileNotSizeable pins the gap between "the Detail is not
// computed" and "the Detail is computed but cannot size THIS profile". A profile can appear in the
// inventory before its per-instance memory is populated (partial detail during detection, or a
// device-manager rollout skew) — the Pod webhook already treats that as retryable. Default must do
// the same rather than fall back to whole-card sizing: the resources it writes stick, because
// Default does not run again once they are set, so the Instance would be permanently sized for a
// whole card while its Pod is rejected forever.
//
// The last case is the guard on the other side: a profile the pool genuinely does not offer stays a
// PERMANENT rejection from validation, and must not be turned into a retry loop.
func TestInstanceWebhook_Default_PartitionProfileNotSizeable(t *testing.T) {
	system.LoopbackCtrlClient.Configure(ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).Build())

	const typeName = "partitioned-partial-detail"

	cases := []struct {
		name string
		// mutate makes the pool's observed Detail partial in one specific way.
		mutate  func(*worker.InstanceType)
		profile string

		wantDefaultRetryable bool // Default rejects as transient
		wantCreateInvalid    bool // Default passes, ValidateCreate rejects as permanent
	}{
		{
			name:    "offered profile with no memory detail is retryable",
			profile: "3g.40gb",
			mutate: func(it *worker.InstanceType) {
				profs := it.Status.Detail.SlicedDetail.Physical.Profiles
				for i := range profs {
					if profs[i].Name == "3g.40gb" {
						profs[i].MemoryMib = 0
					}
				}
			},
			wantDefaultRetryable: true,
		},
		{
			name:    "offered profile with no per-card VRAM is retryable",
			profile: "3g.40gb",
			mutate: func(it *worker.InstanceType) {
				it.Status.Detail.Memory = ""
			},
			wantDefaultRetryable: true,
		},
		{
			name:              "unoffered profile stays a permanent rejection",
			profile:           "9g.90gb",
			mutate:            func(*worker.InstanceType) {},
			wantCreateInvalid: true,
		},
	}

	for _, c := range cases {
		c := c
		t.Run(c.name, func(t *testing.T) {
			instType := partitionedInstanceType(typeName)
			c.mutate(instType)
			w := newInstanceWebhook(instType)

			newInst := func() *workercore.Instance {
				inst := webhookInstance("a", typeName)
				acc := resource.MustParse("1")
				inst.Spec.Resources = &workercore.InstanceResources{
					Accelerator:                   &acc,
					AcceleratorPartitionedProfile: c.profile,
				}
				return inst
			}

			inst := newInst()
			derr := w.Default(context.Background(), inst)
			if c.wantDefaultRetryable {
				require.Error(t, derr, "Default must reject a profile it cannot size")
				assert.True(t, kerrors.IsInternalError(derr),
					"the rejection is transient (retryable), not a permanent Invalid")
				assert.True(t, inst.Spec.Resources.CPU.IsZero(),
					"no whole-card sizing may be written when the profile cannot be sized")
				assert.True(t, inst.Spec.Resources.RAM.IsZero(),
					"no whole-card sizing may be written when the profile cannot be sized")
				return
			}

			require.NoError(t, derr, "Default must not turn a permanent condition into a retry")
			_, cerr := w.ValidateCreate(context.Background(), newInst())
			if c.wantCreateInvalid {
				require.Error(t, cerr, "an unoffered profile must be rejected")
				assert.False(t, kerrors.IsInternalError(cerr),
					"an unoffered profile is a permanent rejection naming the offered set")
			}
		})
	}
}

func TestInstanceWebhook_InactiveInstanceType(t *testing.T) {
	const typeName = "inactive-type"
	inactiveType := pinnedType(typeName)
	inactiveType.Spec.Inactive = true
	w := newInstanceWebhook(inactiveType)

	t.Run("creating a running instance on an inactive instance type is rejected", func(t *testing.T) {
		inst := webhookInstance("a", typeName)
		inst.Spec.Stop = false
		_, err := w.ValidateCreate(context.Background(), inst)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "spec.type: Forbidden: instance type inactive-type is inactive")
	})

	t.Run("creating a stopped instance on an inactive instance type is allowed", func(t *testing.T) {
		inst := webhookInstance("a", typeName)
		inst.Spec.Stop = true
		_, err := w.ValidateCreate(context.Background(), inst)
		require.NoError(t, err)
	})

	t.Run("starting a stopped instance on an inactive instance type is rejected", func(t *testing.T) {
		instOld := webhookInstance("a", typeName)
		instOld.Spec.Stop = true
		instOld.Status.Phase = workerctrl.InstancePhaseStopped
		inst := instOld.DeepCopy()
		inst.Spec.Stop = false
		_, err := w.ValidateUpdate(context.Background(), instOld, inst)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "spec.type: Forbidden: instance type inactive-type is inactive")
	})
}

func TestInstanceWebhook_ValidateCreate_Interface(t *testing.T) {
	const accelTypeName = "accel-type"
	const cpuTypeName = "cpu-type"

	accelType := &worker.InstanceType{
		ObjectMeta: meta.ObjectMeta{Name: accelTypeName},
		Spec: workercore.InstanceTypeSpec{
			Acceleratable: true,
			UnitResources: workercore.InstanceTypeUnitResources{CPU: "4", RAM: "16Gi"},
			LocalStorage:  "100Gi",
		},
		Status: workercore.InstanceTypeStatus{
			Detail:      workercore.InstanceTypeDetail{Manufacturer: "nvidia"},
			Accelerator: workercore.InstanceTypeResource{OnceMaxRequest: resource.MustParse("4"), Capacity: resource.MustParse("4")},
		},
	}
	cpuType := &worker.InstanceType{
		ObjectMeta: meta.ObjectMeta{Name: cpuTypeName},
		Spec: workercore.InstanceTypeSpec{
			Acceleratable: false,
			UnitResources: workercore.InstanceTypeUnitResources{CPU: "1", RAM: "4Gi"},
			LocalStorage:  "100Gi",
		},
		Status: workercore.InstanceTypeStatus{
			CPU: workercore.InstanceTypeResource{OnceMaxRequest: resource.MustParse("16"), Capacity: resource.MustParse("16")},
		},
	}

	qtyPtr := func(s string) *resource.Quantity {
		q := resource.MustParse(s)
		return &q
	}

	cases := []struct {
		name string

		instType string
		stop     bool
		iface    *resource.Quantity

		wantErr    bool
		wantErrSub string
	}{
		{
			name:     "accelerated type with nil interface admitted",
			instType: accelTypeName,
		},
		{
			name:     "accelerated type with zero interface admitted",
			instType: accelTypeName,
			iface:    qtyPtr("0"),
		},
		{
			name:     "accelerated type with one interface admitted",
			instType: accelTypeName,
			iface:    qtyPtr("1"),
		},
		{
			name:     "accelerated type with two interfaces admitted",
			instType: accelTypeName,
			iface:    qtyPtr("2"),
		},
		{
			name:       "accelerated type with negative interface rejected",
			instType:   accelTypeName,
			iface:      qtyPtr("-1"),
			wantErr:    true,
			wantErrSub: "spec.resources.interface",
		},
		{
			name:       "accelerated type with fractional interface rejected",
			instType:   accelTypeName,
			iface:      qtyPtr("1500m"),
			wantErr:    true,
			wantErrSub: "spec.resources.interface",
		},
		{
			name:     "cpu-only type with zero interface admitted",
			instType: cpuTypeName,
			iface:    qtyPtr("0"),
		},
		{
			name:     "cpu-only type with positive interface admitted",
			instType: cpuTypeName,
			iface:    qtyPtr("2"),
		},
		{
			name:       "cpu-only type with negative interface rejected",
			instType:   cpuTypeName,
			iface:      qtyPtr("-1"),
			wantErr:    true,
			wantErrSub: "spec.resources.interface",
		},
		{
			name:       "cpu-only type with fractional interface rejected",
			instType:   cpuTypeName,
			iface:      qtyPtr("1500m"),
			wantErr:    true,
			wantErrSub: "spec.resources.interface",
		},
		{
			name:     "stopped create with valid interface admitted even when type missing",
			instType: "missing-type",
			stop:     true,
			iface:    qtyPtr("2"),
		},
		{
			name:       "stopped create with negative interface rejected",
			instType:   "missing-type",
			stop:       true,
			iface:      qtyPtr("-1"),
			wantErr:    true,
			wantErrSub: "spec.resources.interface",
		},
		{
			name:       "stopped create with fractional interface rejected",
			instType:   "missing-type",
			stop:       true,
			iface:      qtyPtr("1500m"),
			wantErr:    true,
			wantErrSub: "spec.resources.interface",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := newInstanceWebhook(accelType, cpuType)

			inst := webhookInstance("a", c.instType)
			inst.Spec.Stop = c.stop
			inst.Spec.Resources = &workercore.InstanceResources{
				CPU:          resource.MustParse("2"),
				RAM:          resource.MustParse("4Gi"),
				LocalStorage: resource.MustParse("10Gi"),
				Interface:    c.iface,
			}
			if c.instType == accelTypeName {
				inst.Spec.Resources.Accelerator = qtyPtr("1")
			}

			_, err := w.ValidateCreate(context.Background(), inst)
			if c.wantErr {
				require.Error(t, err)
				if c.wantErrSub != "" {
					assert.Contains(t, err.Error(), c.wantErrSub)
				}
				return
			}
			assert.NoError(t, err)
		})
	}
}

func TestInstanceWebhook_ValidateUpdate_Interface(t *testing.T) {
	const accelTypeName = "accel-type"
	const cpuTypeName = "cpu-type"

	accelType := &worker.InstanceType{
		ObjectMeta: meta.ObjectMeta{Name: accelTypeName},
		Spec: workercore.InstanceTypeSpec{
			Acceleratable: true,
			UnitResources: workercore.InstanceTypeUnitResources{CPU: "4", RAM: "16Gi"},
			LocalStorage:  "100Gi",
		},
		Status: workercore.InstanceTypeStatus{
			Detail:      workercore.InstanceTypeDetail{Manufacturer: "nvidia"},
			Accelerator: workercore.InstanceTypeResource{OnceMaxRequest: resource.MustParse("4"), Capacity: resource.MustParse("4")},
		},
	}
	cpuType := &worker.InstanceType{
		ObjectMeta: meta.ObjectMeta{Name: cpuTypeName},
		Spec: workercore.InstanceTypeSpec{
			Acceleratable: false,
			UnitResources: workercore.InstanceTypeUnitResources{CPU: "1", RAM: "4Gi"},
			LocalStorage:  "100Gi",
		},
		Status: workercore.InstanceTypeStatus{
			CPU: workercore.InstanceTypeResource{OnceMaxRequest: resource.MustParse("16"), Capacity: resource.MustParse("16")},
		},
	}

	qtyPtr := func(s string) *resource.Quantity {
		q := resource.MustParse(s)
		return &q
	}

	cases := []struct {
		name string

		instType string
		oldStop  bool
		newStop  bool
		oldIface *resource.Quantity
		newIface *resource.Quantity

		wantErr    bool
		wantErrSub string
	}{
		{
			name:     "running instance keeping interface unchanged admitted",
			instType: accelTypeName,
			oldIface: qtyPtr("1"),
			newIface: qtyPtr("1"),
		},
		{
			name:       "running instance adding interface rejected as immutable",
			instType:   accelTypeName,
			oldIface:   nil,
			newIface:   qtyPtr("1"),
			wantErr:    true,
			wantErrSub: "spec.resources",
		},
		{
			name:       "running instance changing interface rejected as immutable",
			instType:   accelTypeName,
			oldIface:   qtyPtr("1"),
			newIface:   qtyPtr("2"),
			wantErr:    true,
			wantErrSub: "spec.resources",
		},
		{
			name:     "stopped instance editing interface while staying stopped admitted",
			instType: accelTypeName,
			oldStop:  true,
			newStop:  true,
			oldIface: qtyPtr("1"),
			newIface: qtyPtr("2"),
		},
		{
			name:     "starting stopped instance with valid interface on accelerated type admitted",
			instType: accelTypeName,
			oldStop:  true,
			newStop:  false,
			oldIface: qtyPtr("2"),
			newIface: qtyPtr("2"),
		},
		{
			name:     "starting stopped instance with valid interface on cpu-only type admitted",
			instType: cpuTypeName,
			oldStop:  true,
			newStop:  false,
			oldIface: qtyPtr("2"),
			newIface: qtyPtr("2"),
		},
		{
			name:     "starting stopped instance with zero interface admitted",
			instType: cpuTypeName,
			oldStop:  true,
			newStop:  false,
			oldIface: qtyPtr("0"),
			newIface: qtyPtr("0"),
		},
		{
			name:       "starting stopped instance with negative interface rejected",
			instType:   accelTypeName,
			oldStop:    true,
			newStop:    false,
			oldIface:   qtyPtr("-1"),
			newIface:   qtyPtr("-1"),
			wantErr:    true,
			wantErrSub: "spec.resources.interface",
		},
		{
			name:       "starting stopped instance with fractional interface rejected",
			instType:   cpuTypeName,
			oldStop:    true,
			newStop:    false,
			oldIface:   qtyPtr("1500m"),
			newIface:   qtyPtr("1500m"),
			wantErr:    true,
			wantErrSub: "spec.resources.interface",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			w := newInstanceWebhook(accelType, cpuType)

			instOld := webhookInstance("a", c.instType)
			instOld.Spec.Stop = c.oldStop
			if c.oldStop {
				instOld.Status.Phase = workerctrl.InstancePhaseStopped
			} else {
				instOld.Status.Phase = workerctrl.InstancePhaseReady
			}
			instOld.Spec.Resources = &workercore.InstanceResources{
				CPU:          resource.MustParse("2"),
				RAM:          resource.MustParse("4Gi"),
				LocalStorage: resource.MustParse("10Gi"),
				Interface:    c.oldIface,
			}
			if c.instType == accelTypeName {
				instOld.Spec.Resources.Accelerator = qtyPtr("1")
			}

			instNew := instOld.DeepCopy()
			instNew.Spec.Stop = c.newStop
			instNew.Spec.Resources.Interface = c.newIface

			_, err := w.ValidateUpdate(context.Background(), instOld, instNew)
			if c.wantErr {
				require.Error(t, err)
				if c.wantErrSub != "" {
					assert.Contains(t, err.Error(), c.wantErrSub)
				}
				return
			}
			assert.NoError(t, err)
		})
	}
}

func TestInstanceWebhook_ExternalAndMixedAllocatorMode(t *testing.T) {
	mkAccelIT := func(name string, mode workercore.DeviceAllocatorMode, ready bool) *worker.InstanceType {
		it := &worker.InstanceType{
			ObjectMeta: meta.ObjectMeta{Name: name},
			Spec: workercore.InstanceTypeSpec{
				Acceleratable: true,
				UnitResources: workercore.InstanceTypeUnitResources{CPU: "8", RAM: "32Gi"},
				LocalStorage:  "100Gi",
			},
			Status: workercore.InstanceTypeStatus{
				Accelerator: workercore.InstanceTypeResource{
					Capacity:       resource.MustParse("4"),
					OnceMaxRequest: resource.MustParse("4"),
					Remaining:      resource.MustParse("4"),
				},
			},
		}
		if ready {
			it.Status.Detail.Manufacturer = "nvidia"
			it.Status.Detail.AllocatorMode = mode
		}
		return it
	}
	cpuIT := &worker.InstanceType{
		ObjectMeta: meta.ObjectMeta{Name: "cpu-it"},
		Spec: workercore.InstanceTypeSpec{
			Acceleratable: false,
			UnitResources: workercore.InstanceTypeUnitResources{CPU: "4", RAM: "16Gi"},
			LocalStorage:  "100Gi",
		},
		Status: workercore.InstanceTypeStatus{
			CPU: workercore.InstanceTypeResource{
				Capacity:       resource.MustParse("16"),
				OnceMaxRequest: resource.MustParse("16"),
				Remaining:      resource.MustParse("16"),
			},
		},
	}

	extIT := mkAccelIT("ext-it", workercore.DeviceAllocatorModeExternal, true)
	extSharedOnlyIT := mkAccelIT("ext-shared-only-it", workercore.DeviceAllocatorModeExternal, true)
	extSharedOnlyIT.Status.Accelerator = workercore.InstanceTypeResource{}
	extSharedOnlyIT.Status.AcceleratorShared = workercore.InstanceTypeResource{
		Capacity:       resource.MustParse("40"),
		OnceMaxRequest: resource.MustParse("40"),
		Remaining:      resource.MustParse("40"),
	}
	mixedIT := mkAccelIT("mixed-it", workercore.DeviceAllocatorModeMixed, true)
	managedIT := mkAccelIT("managed-it", workercore.DeviceAllocatorModeManaged, true)
	notReadyIT := mkAccelIT("notready-it", "", false)

	sshKey := &core.LocalObjectReference{Name: "my-ssh-key"}
	qty := func(v string) *resource.Quantity {
		q := resource.MustParse(v)
		return &q
	}

	mkInst := func(itName string, ssh *core.LocalObjectReference, ress *workercore.InstanceResources) *workercore.Instance {
		inst := webhookInstance("inst", itName)
		inst.Spec.SSHPublicKey = ssh
		inst.Spec.Resources = ress
		return inst
	}

	baseRess := func(acc *resource.Quantity) *workercore.InstanceResources {
		return &workercore.InstanceResources{
			CPU:          resource.MustParse("4"),
			RAM:          resource.MustParse("16Gi"),
			LocalStorage: resource.MustParse("10Gi"),
			Accelerator:  acc,
		}
	}

	createCases := []struct {
		name          string
		inst          *workercore.Instance
		wantErr       bool
		wantRetryable bool
		wantSubstr    string
	}{
		{
			name: "Create accelerated SSH (accelerator=1) allowed on External Exclusive pool",
			inst: mkInst("ext-it", sshKey, baseRess(qty("1"))),
		},
		{
			name: "Create accelerated SSH (accelerator=nil) allowed on External Exclusive pool",
			inst: mkInst("ext-it", sshKey, baseRess(nil)),
		},
		{
			name: "Create accelerated SSH (Resources=nil) allowed on External Exclusive pool",
			inst: mkInst("ext-it", sshKey, nil),
		},
		{
			name: "Create accelerated SSH (accelerator=1) allowed on Mixed pool",
			inst: mkInst("mixed-it", sshKey, baseRess(qty("1"))),
		},
		{
			name: "Create accelerated SSH (accelerator=nil) allowed on Mixed pool",
			inst: mkInst("mixed-it", sshKey, baseRess(nil)),
		},
		{
			name: "Create accelerated SSH allowed on Managed pool",
			inst: mkInst("managed-it", sshKey, baseRess(qty("1"))),
		},
		{
			name: "Create accelerated SSH allowed even when pool detail not ready (whole-card)",
			inst: mkInst("notready-it", sshKey, baseRess(qty("1"))),
		},
		{
			name: "Create CPU-only SSH allowed",
			inst: mkInst("cpu-it", sshKey, baseRess(nil)),
		},
		{
			name: "Create accelerator=0 SSH allowed on External Exclusive pool",
			inst: mkInst("ext-it", sshKey, baseRess(qty("0"))),
		},
		{
			name: "Create accelerator=0 SSH allowed on External Shared-only pool",
			inst: mkInst("ext-shared-only-it", sshKey, baseRess(qty("0"))),
		},
		{
			name: "Create accelerator=0 SSH allowed on Mixed pool",
			inst: mkInst("mixed-it", sshKey, baseRess(qty("0"))),
		},
		{
			name:       "Create whole-card accelerator=1 rejected on External Shared-only pool (EX=0, SH>0)",
			inst:       mkInst("ext-shared-only-it", nil, baseRess(qty("1"))),
			wantErr:    true,
			wantSubstr: "in shared-only mode",
		},
		{
			name:       "Create whole-card SSH accelerator=1 rejected on External Shared-only pool (EX=0, SH>0)",
			inst:       mkInst("ext-shared-only-it", sshKey, baseRess(qty("1"))),
			wantErr:    true,
			wantSubstr: "in shared-only mode",
		},
		{
			name:       "Create whole-card accelerator=nil rejected on External Shared-only pool (EX=0, SH>0)",
			inst:       mkInst("ext-shared-only-it", nil, baseRess(nil)),
			wantErr:    true,
			wantSubstr: "in shared-only mode",
		},
		{
			name:       "Create whole-card Resources=nil rejected on External Shared-only pool (EX=0, SH>0)",
			inst:       mkInst("ext-shared-only-it", nil, nil),
			wantErr:    true,
			wantSubstr: "in shared-only mode",
		},
		{
			name: "Create non-SSH accelerated whole-card Instance allowed on External pool",
			inst: mkInst("ext-it", nil, baseRess(qty("2"))),
		},
		{
			name: "Create non-SSH accelerated whole-card Instance allowed on Mixed pool",
			inst: mkInst("mixed-it", nil, baseRess(qty("2"))),
		},
		{
			name: "Create logically sliced Instance rejected with actionable opt-in error on External pool",
			inst: mkInst("ext-it", nil, &workercore.InstanceResources{
				CPU:                               resource.MustParse("4"),
				RAM:                               resource.MustParse("16Gi"),
				LocalStorage:                      resource.MustParse("10Gi"),
				Accelerator:                       qty("1"),
				AcceleratorSlicedMemoryPercentage: 50,
			}),
			wantErr:    true,
			wantSubstr: "global.manufacturers.<mfr>.allocator.enabled=true",
		},
		{
			name: "Create partitioned Instance rejected with actionable opt-in error on External pool",
			inst: mkInst("ext-it", nil, &workercore.InstanceResources{
				CPU:                           resource.MustParse("4"),
				RAM:                           resource.MustParse("16Gi"),
				LocalStorage:                  resource.MustParse("10Gi"),
				Accelerator:                   qty("1"),
				AcceleratorPartitionedProfile: "2g.20gb",
			}),
			wantErr:    true,
			wantSubstr: "global.manufacturers.<mfr>.allocator.enabled=true",
		},
	}

	w := newInstanceWebhook(extIT, extSharedOnlyIT, mixedIT, managedIT, notReadyIT, cpuIT)
	for _, c := range createCases {
		t.Run(c.name, func(t *testing.T) {
			_, err := w.ValidateCreate(context.Background(), c.inst)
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

	updateCases := []struct {
		name          string
		oldInst       *workercore.Instance
		newInst       *workercore.Instance
		wantErr       bool
		wantRetryable bool
		wantSubstr    string
	}{
		{
			name: "Start-from-Stopped accelerated SSH (accelerator=1) allowed on External Exclusive pool",
			oldInst: func() *workercore.Instance {
				i := mkInst("ext-it", sshKey, baseRess(qty("1")))
				i.Spec.Stop = true
				i.Status.Phase = workerctrl.InstancePhaseStopped
				return i
			}(),
			newInst: mkInst("ext-it", sshKey, baseRess(qty("1"))),
		},
		{
			name: "Start-from-Stopped accelerated SSH (accelerator=nil) allowed on Mixed pool",
			oldInst: func() *workercore.Instance {
				i := mkInst("mixed-it", sshKey, baseRess(nil))
				i.Spec.Stop = true
				i.Status.Phase = workerctrl.InstancePhaseStopped
				return i
			}(),
			newInst: mkInst("mixed-it", sshKey, baseRess(nil)),
		},
		{
			name: "Start-from-Stopped whole-card rejected on External Shared-only pool",
			oldInst: func() *workercore.Instance {
				i := mkInst("ext-shared-only-it", sshKey, baseRess(qty("1")))
				i.Spec.Stop = true
				i.Status.Phase = workerctrl.InstancePhaseStopped
				return i
			}(),
			newInst:    mkInst("ext-shared-only-it", sshKey, baseRess(qty("1"))),
			wantErr:    true,
			wantSubstr: "shared-only",
		},
		{
			name: "Start-from-Stopped accelerator=0 SSH allowed on External Shared-only pool",
			oldInst: func() *workercore.Instance {
				i := mkInst("ext-shared-only-it", sshKey, baseRess(qty("0")))
				i.Spec.Stop = true
				i.Status.Phase = workerctrl.InstancePhaseStopped
				return i
			}(),
			newInst: mkInst("ext-shared-only-it", sshKey, baseRess(qty("0"))),
		},
		{
			name: "Start-from-Stopped non-SSH accelerated allowed on External pool",
			oldInst: func() *workercore.Instance {
				i := mkInst("ext-it", nil, baseRess(qty("1")))
				i.Spec.Stop = true
				i.Status.Phase = workerctrl.InstancePhaseStopped
				return i
			}(),
			newInst: mkInst("ext-it", nil, baseRess(qty("1"))),
		},
		{
			name: "Stop of pre-existing accelerated SSH Instance allowed on External pool",
			oldInst: func() *workercore.Instance {
				i := mkInst("ext-it", sshKey, baseRess(qty("1")))
				i.Status.Phase = workerctrl.InstancePhaseReady
				return i
			}(),
			newInst: func() *workercore.Instance {
				i := mkInst("ext-it", sshKey, baseRess(qty("1")))
				i.Spec.Stop = true
				i.Status.Phase = workerctrl.InstancePhaseReady
				return i
			}(),
		},
		{
			name: "Stop of pre-existing accelerated SSH Instance allowed on Mixed pool",
			oldInst: func() *workercore.Instance {
				i := mkInst("mixed-it", sshKey, baseRess(qty("1")))
				i.Status.Phase = workerctrl.InstancePhaseReady
				return i
			}(),
			newInst: func() *workercore.Instance {
				i := mkInst("mixed-it", sshKey, baseRess(qty("1")))
				i.Spec.Stop = true
				i.Status.Phase = workerctrl.InstancePhaseReady
				return i
			}(),
		},
	}

	for _, c := range updateCases {
		t.Run(c.name, func(t *testing.T) {
			_, err := w.ValidateUpdate(context.Background(), c.oldInst, c.newInst)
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

	t.Run("Delete of pre-existing accelerated SSH Instance allowed on External and Mixed pools", func(t *testing.T) {
		_, err := w.ValidateDelete(context.Background(), mkInst("ext-it", sshKey, baseRess(qty("1"))))
		require.NoError(t, err)
		_, err = w.ValidateDelete(context.Background(), mkInst("mixed-it", sshKey, baseRess(qty("1"))))
		require.NoError(t, err)
	})
}

func TestInstanceWebhook_ReservedSSHMountPaths(t *testing.T) {
	w := newInstanceWebhook(pinnedType("cpu-it"))
	sshKey := &core.LocalObjectReference{Name: "ssh-pub"}

	cases := []struct {
		name        string
		ssh         *core.LocalObjectReference
		volumeMount string
		addMount    string
		wantErr     bool
	}{
		{
			name:        "SSH Instance rejects spec.volumeMount equal to /var/run/gpustack/ssh",
			ssh:         sshKey,
			volumeMount: "/var/run/gpustack/ssh",
			wantErr:     true,
		},
		{
			name:        "SSH Instance rejects spec.volumeMount nested under /var/run/sshd-authorized-keys",
			ssh:         sshKey,
			volumeMount: "/var/run/sshd-authorized-keys/sub",
			wantErr:     true,
		},
		{
			name:        "SSH Instance rejects additionalVolumes mountPath equal to /var/run/gpustack/ssh",
			ssh:         sshKey,
			volumeMount: "/workspace",
			addMount:    "/var/run/gpustack/ssh",
			wantErr:     true,
		},
		{
			name:        "SSH Instance rejects additionalVolumes mountPath equal to /var/run/sshd-authorized-keys",
			ssh:         sshKey,
			volumeMount: "/workspace",
			addMount:    "/var/run/sshd-authorized-keys",
			wantErr:     true,
		},
		{
			name:        "SSH Instance rejects parent ancestor /var/run/gpustack shadowing /var/run/gpustack/ssh",
			ssh:         sshKey,
			volumeMount: "/workspace",
			addMount:    "/var/run/gpustack",
			wantErr:     true,
		},
		{
			name:        "SSH Instance rejects /run/gpustack/ssh symlink alias",
			ssh:         sshKey,
			volumeMount: "/run/gpustack/ssh",
			wantErr:     true,
		},
		{
			name:        "SSH Instance rejects /run/sshd-authorized-keys symlink alias",
			ssh:         sshKey,
			volumeMount: "/workspace",
			addMount:    "/run/sshd-authorized-keys",
			wantErr:     true,
		},
		{
			name:        "SSH Instance rejects parent /run shadowing /run/gpustack/ssh",
			ssh:         sshKey,
			volumeMount: "/workspace",
			addMount:    "/run",
			wantErr:     true,
		},
		{
			name:        "non-SSH Instance allows /var/run/gpustack/ssh mountPath",
			ssh:         nil,
			volumeMount: "/workspace",
			addMount:    "/var/run/gpustack/ssh",
			wantErr:     false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inst := webhookInstance("inst-ssh-mount", "cpu-it")
			inst.Spec.SSHPublicKey = tc.ssh
			inst.Spec.VolumeMount = tc.volumeMount
			if tc.addMount != "" {
				inst.Spec.AdditionalVolumes = []workercore.InstanceAdditionalVolume{{
					MountPath: tc.addMount,
					ConfigMap: &core.LocalObjectReference{Name: "my-cm"},
				}}
			}
			_, err := w.ValidateCreate(context.Background(), inst)
			if tc.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "reserved SSH path")
			} else {
				require.NoError(t, err)
			}
		})
	}

	t.Run("Start-from-Stopped SSH Instance rejects reserved /var/run/gpustack/ssh mountPath", func(t *testing.T) {
		oldInst := webhookInstance("inst-ssh-start", "cpu-it")
		oldInst.Spec.Stop = true
		oldInst.Status.Phase = workerctrl.InstancePhaseStopped
		newInst := webhookInstance("inst-ssh-start", "cpu-it")
		newInst.Spec.SSHPublicKey = sshKey
		newInst.Spec.VolumeMount = "/var/run/gpustack/ssh"
		_, err := w.ValidateUpdate(context.Background(), oldInst, newInst)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "reserved SSH path")
	})
}
