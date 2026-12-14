package deviceplugin

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	deviceplugin "k8s.io/kubelet/pkg/apis/deviceplugin/v1beta1"
	"k8s.io/utils/ptr"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	ctrlintercept "sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/kubeclients/kubernetes/scheme"
	"gpustack.ai/gpustack/pkg/nodefeature"
	"gpustack.ai/gpustack/pkg/utils/hostfs"
)

// rdmaAllocateFixture stands everything an Allocate reads: a sysfs tree mapping RDMA device names
// to verbs entries, and a device-node tree the response's existence check stats. Plain files stand
// in for character devices, which is the only fact that check reads, so a test never touches the
// host's real /sys or /dev/infiniband.
type rdmaAllocateFixture struct {
	sysfs  *verbsFixture
	devDir string
}

func newRdmaAllocateFixture(t *testing.T) *rdmaAllocateFixture {
	t.Helper()

	f := &rdmaAllocateFixture{
		sysfs:  newVerbsFixture(t),
		devDir: filepath.Join(t.TempDir(), "dev", "infiniband"),
	}
	require.NoError(t, os.MkdirAll(f.devDir, 0o755))

	origSysfs, origDev := rdmaSysfsRoot, rdmaDevNodesDir
	rdmaSysfsRoot, rdmaDevNodesDir = f.sysfs.root, f.devDir
	t.Cleanup(func() { rdmaSysfsRoot, rdmaDevNodesDir = origSysfs, origDev })

	return f
}

// mapVerbs plants the sysfs fact that one RDMA device name resolves to one verbs entry.
func (f *rdmaAllocateFixture) mapVerbs(name, entry string) {
	f.sysfs.addVerbsClassEntry(entry, name)
}

// writeNode stands one device node in the tree the response stats. Its absence from that tree is
// a genuine absence, so a case can name the host that lacks a node.
func (f *rdmaAllocateFixture) writeNode(name string) {
	f.sysfs.t.Helper()
	require.NoError(f.sysfs.t, os.WriteFile(filepath.Join(f.devDir, name), nil, 0o600))
}

// nodePath is where the fixture stands one device node.
func (f *rdmaAllocateFixture) nodePath(name string) string {
	return filepath.Join(f.devDir, name)
}

// rdmaDeviceSpec renders one injected device as comparable plain values: the host path, the
// container path and the permissions. The proto messages themselves carry internal marshaling
// state once they have been logged, which a deep comparison would trip over without saying
// anything about the grant.
type rdmaDeviceSpec struct {
	HostPath      string
	ContainerPath string
	Permissions   string
}

// deviceSpecsOf renders the specs a response carries, in order. Every field the container
// depends on is rendered: a wrong container path or permission fails the same way a wrong
// host path does.
func deviceSpecsOf(ctrResp *ContainerAllocateResponse) []rdmaDeviceSpec {
	specs := make([]rdmaDeviceSpec, 0, len(ctrResp.Devices))
	for _, d := range ctrResp.Devices {
		specs = append(specs, rdmaDeviceSpec{
			HostPath:      d.HostPath,
			ContainerPath: d.ContainerPath,
			Permissions:   d.Permissions,
		})
	}
	return specs
}

// allocateRequest builds the request kubelet sends for one container holding the given device IDs.
func allocateRequest(ids ...string) *AllocateRequest {
	return &AllocateRequest{ContainerRequests: []*ContainerAllocateRequest{{DevicesIds: ids}}}
}

// TestRDMAServer_Allocate pins the response a granted endpoint earns: its own verbs character
// device and never a sibling's, the node-level connection manager once however many endpoints were
// granted, the NCCL variable carrying the granted devices as an exact filter, and the unified
// plain variable carrying the same devices without the filter mark.
func TestRDMAServer_Allocate(t *testing.T) {
	const nodeName = "node-rdma-alloc"

	cases := []struct {
		name string
		mode workercore.DeviceAllocationMode
		// ifaces is the interface inventory.
		ifaces []workercore.DeviceInterface
		// ids are the granted device IDs, in whatever order the case wants to hand them.
		ids []string
		// verbs maps each RDMA device name to the sysfs entry resolving it.
		verbs map[string]string
		// nodes are the device nodes the host carries, by entry name.
		nodes []string
		// wantPaths are the injected device node paths, in order.
		wantPaths []string
		// wantEnvs is the response's complete environment, spelled out literally: the exact NCCL
		// filter and the served family's plain list, and never another family's key.
		wantEnvs map[string]string
	}{
		{
			// The sibling's node is present on the host, so an implementation that injects
			// "some endpoint's" device produces a different, still-valid path and fails: one
			// endpoint cannot stand in for the other.
			name: "one granted endpoint injects its own verbs device and not a sibling's",
			mode: workercore.DeviceAllocationModeShared,
			ifaces: []workercore.DeviceInterface{
				wholeFunctionIface("ib0", "0", "mlx5_0", nil),
				wholeFunctionIface("eth1", "1", "rxe0_eth1", nil),
			},
			ids:       []string{"mlx5_0:mlx5_0:0000"},
			verbs:     map[string]string{"mlx5_0": "uverbs1", "rxe0_eth1": "uverbs0"},
			nodes:     []string{"uverbs0", "uverbs1", "rdma_cm"},
			wantPaths: []string{"uverbs1", "rdma_cm"},
			wantEnvs: map[string]string{
				"NCCL_IB_HCA":           "=mlx5_0",
				"GPUSTACK_RDMA_DEVICES": "mlx5_0",
			},
		},
		{
			// The two names sort mlx5_0 before rxe0_eth1, so both the filter and the plain list
			// come out in name order, and the devices follow them.
			name: "two granted endpoints carry the connection manager once",
			mode: workercore.DeviceAllocationModeShared,
			ifaces: []workercore.DeviceInterface{
				wholeFunctionIface("ib0", "0", "mlx5_0", nil),
				wholeFunctionIface("eth1", "1", "rxe0_eth1", nil),
			},
			ids:       []string{"mlx5_0:mlx5_0:0000", "rxe0_eth1:rxe0_eth1:0000"},
			verbs:     map[string]string{"mlx5_0": "uverbs1", "rxe0_eth1": "uverbs0"},
			nodes:     []string{"uverbs0", "uverbs1", "rdma_cm"},
			wantPaths: []string{"uverbs1", "uverbs0", "rdma_cm"},
			wantEnvs: map[string]string{
				"NCCL_IB_HCA":           "=mlx5_0,rxe0_eth1",
				"GPUSTACK_RDMA_DEVICES": "mlx5_0,rxe0_eth1",
			},
		},
		{
			// A second token on one endpoint is a second claim on the same thing: the endpoint's
			// device is injected once and named once, never twice.
			name: "two tokens of one endpoint inject it once",
			mode: workercore.DeviceAllocationModeShared,
			ifaces: []workercore.DeviceInterface{
				wholeFunctionIface("ib0", "0", "mlx5_0", nil),
			},
			ids:       []string{"mlx5_0:mlx5_0:0001", "mlx5_0:mlx5_0:0000"},
			verbs:     map[string]string{"mlx5_0": "uverbs1"},
			nodes:     []string{"uverbs1", "rdma_cm"},
			wantPaths: []string{"uverbs1", "rdma_cm"},
			wantEnvs: map[string]string{
				"NCCL_IB_HCA":           "=mlx5_0",
				"GPUSTACK_RDMA_DEVICES": "mlx5_0",
			},
		},
		{
			// The granted IDs arrive in reverse lexical order, and the sorted name list is
			// observable in the value itself: an implementation trusting the grant order emits
			// the pair the other way round.
			name: "granted names come out sorted whatever order the IDs arrived in",
			mode: workercore.DeviceAllocationModeShared,
			ifaces: []workercore.DeviceInterface{
				wholeFunctionIface("ib0", "0", "mlx5_1", nil),
				wholeFunctionIface("eth1", "1", "mlx5_10", nil),
			},
			ids:       []string{"mlx5_10:mlx5_10:0000", "mlx5_1:mlx5_1:0000"},
			verbs:     map[string]string{"mlx5_1": "uverbs1", "mlx5_10": "uverbs10"},
			nodes:     []string{"uverbs1", "uverbs10", "rdma_cm"},
			wantPaths: []string{"uverbs1", "uverbs10", "rdma_cm"},
			wantEnvs: map[string]string{
				"NCCL_IB_HCA":           "=mlx5_1,mlx5_10",
				"GPUSTACK_RDMA_DEVICES": "mlx5_1,mlx5_10",
			},
		},
		{
			// mlx5_10 is on the host -- sysfs resolves it and its node is present -- so a filter
			// that prefix-matched would name a second adapter too, and a grant that wandered
			// would inject the sibling's still-valid node. The '=' keeps mlx5_1 meaning mlx5_1.
			name: "an exact filter naming mlx5_1 does not also claim mlx5_10",
			mode: workercore.DeviceAllocationModeShared,
			ifaces: []workercore.DeviceInterface{
				wholeFunctionIface("ib0", "0", "mlx5_1", nil),
				wholeFunctionIface("eth1", "1", "mlx5_10", nil),
			},
			ids:       []string{"mlx5_1:mlx5_1:0000"},
			verbs:     map[string]string{"mlx5_1": "uverbs1", "mlx5_10": "uverbs10"},
			nodes:     []string{"uverbs1", "uverbs10", "rdma_cm"},
			wantPaths: []string{"uverbs1", "rdma_cm"},
			wantEnvs: map[string]string{
				"NCCL_IB_HCA":           "=mlx5_1",
				"GPUSTACK_RDMA_DEVICES": "mlx5_1",
			},
		},
		{
			// Two netdevs of the record bound to one HCA deduplicate to one endpoint and inject
			// the HCA once even when multiple tokens are granted.
			name: "two netdevs bound to one HCA inject it once",
			mode: workercore.DeviceAllocationModeShared,
			ifaces: []workercore.DeviceInterface{
				wholeFunctionIface("ib0", "0", "mlx5_0", nil),
				wholeFunctionIface("ib1", "0", "mlx5_0", nil),
			},
			ids:       []string{"mlx5_0:mlx5_0:0000", "mlx5_0:mlx5_0:0001"},
			verbs:     map[string]string{"mlx5_0": "uverbs1"},
			nodes:     []string{"uverbs1", "rdma_cm"},
			wantPaths: []string{"uverbs1", "rdma_cm"},
			wantEnvs: map[string]string{
				"NCCL_IB_HCA":           "=mlx5_0",
				"GPUSTACK_RDMA_DEVICES": "mlx5_0",
			},
		},
		{
			name: "a host with no connection manager is not an error",
			mode: workercore.DeviceAllocationModeShared,
			ifaces: []workercore.DeviceInterface{
				wholeFunctionIface("ib0", "0", "mlx5_0", nil),
			},
			ids:       []string{"mlx5_0:mlx5_0:0000"},
			verbs:     map[string]string{"mlx5_0": "uverbs1"},
			nodes:     []string{"uverbs1"},
			wantPaths: []string{"uverbs1"},
			wantEnvs: map[string]string{
				"NCCL_IB_HCA":           "=mlx5_0",
				"GPUSTACK_RDMA_DEVICES": "mlx5_0",
			},
		},
		{
			name: "an exclusive grant injects its endpoint",
			mode: workercore.DeviceAllocationModeExclusive,
			ifaces: []workercore.DeviceInterface{
				wholeFunctionIface("ib0", "0", "mlx5_0", nil),
			},
			ids:       []string{"mlx5_0:mlx5_0:0000"},
			verbs:     map[string]string{"mlx5_0": "uverbs1"},
			nodes:     []string{"uverbs1", "rdma_cm"},
			wantPaths: []string{"uverbs1", "rdma_cm"},
			wantEnvs: map[string]string{
				"NCCL_IB_HCA":           "=mlx5_0",
				"GPUSTACK_RDMA_DEVICES": "mlx5_0",
			},
		},
		{
			// A partitioned grant names one virtual function; its sibling VF's node is present,
			// so a grant that wandered would inject a different, still-valid path and fail.
			name: "a partitioned grant injects its virtual function and not its sibling's",
			mode: workercore.DeviceAllocationModePartitioned,
			ifaces: []workercore.DeviceInterface{
				sriovPF("pf0", "0",
					rdmaVF("vf0", "", "mlx5_1", nil),
					rdmaVF("vf1", "", "mlx5_2", nil)),
			},
			ids:       []string{"mlx5_1:mlx5_1:0000"},
			verbs:     map[string]string{"mlx5_1": "uverbs2", "mlx5_2": "uverbs3"},
			nodes:     []string{"uverbs2", "uverbs3", "rdma_cm"},
			wantPaths: []string{"uverbs2", "rdma_cm"},
			wantEnvs: map[string]string{
				"NCCL_IB_HCA":           "=mlx5_1",
				"GPUSTACK_RDMA_DEVICES": "mlx5_1",
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newRdmaAllocateFixture(t)
			for name, entry := range c.verbs {
				f.mapVerbs(name, entry)
			}
			for _, node := range c.nodes {
				f.writeNode(node)
			}

			rec := &DevicesReconciler{NodeName: nodeName, Client: nodeFixture(rdmaDevices(nodeName, c.ifaces...))}
			resp, err := rdmaTestServer(t, c.mode, rec).Allocate(context.Background(), allocateRequest(c.ids...))
			require.NoError(t, err)
			require.Len(t, resp.ContainerResponses, 1)

			ctrResp := resp.ContainerResponses[0]
			// Every DeviceSpec field is spelled out from the fixture's node path: NewDevice
			// derives both paths from the one node, and the permission is the "rw" grant.
			want := make([]rdmaDeviceSpec, 0, len(c.wantPaths))
			for _, p := range c.wantPaths {
				want = append(want, rdmaDeviceSpec{
					HostPath:      f.nodePath(p),
					ContainerPath: f.nodePath(p),
					Permissions:   "rw",
				})
			}
			assert.Equal(t, want, deviceSpecsOf(ctrResp))
			assert.Equal(t, c.wantEnvs, ctrResp.Envs)
			assert.Empty(t, ctrResp.Mounts)
			assert.Empty(t, ctrResp.Annotations)
			assert.Empty(t, ctrResp.CdiDevices)
		})
	}
}

// TestRDMAServer_Allocate_Refuses pins the refusals: a token that does not parse, or that names no
// endpoint of the family being served, is refused rather than silently dropped, and so is an
// endpoint whose verbs device cannot be resolved or is absent from the host. A response that
// quietly grants less than was asked is the silent half-grant this resource exists to end.
func TestRDMAServer_Allocate_Refuses(t *testing.T) {
	const nodeName = "node-rdma-refuse"

	cases := []struct {
		name   string
		mode   workercore.DeviceAllocationMode
		ifaces []workercore.DeviceInterface
		ids    []string
		verbs  map[string]string
		nodes  []string
		// wantErr holds substrings the error must carry, every one of them.
		wantErr []string
	}{
		{
			name:    "an unparseable device id",
			mode:    workercore.DeviceAllocationModeShared,
			ifaces:  []workercore.DeviceInterface{wholeFunctionIface("ib0", "0", "mlx5_0", nil)},
			ids:     []string{"ib0"},
			verbs:   map[string]string{"mlx5_0": "uverbs1"},
			nodes:   []string{"uverbs1"},
			wantErr: []string{"invalid device id", `"ib0"`},
		},
		{
			name:   "a device id naming no endpoint of the inventory",
			mode:   workercore.DeviceAllocationModeShared,
			ifaces: []workercore.DeviceInterface{wholeFunctionIface("ib0", "0", "mlx5_0", nil)},
			ids:    []string{"mlx5_9:mlx5_9:0000"},
			verbs:  map[string]string{"mlx5_0": "uverbs1"},
			nodes:  []string{"uverbs1"},
			wantErr: []string{
				"names no RDMA endpoint",
				`"mlx5_9:mlx5_9:0000"`,
			},
		},
		{
			// A partitioned endpoint is not served under a whole-function family, so its token
			// resolves to nothing here and must be refused, not half-granted.
			name: "a token of a partitioned endpoint under a whole-function family",
			mode: workercore.DeviceAllocationModeShared,
			ifaces: []workercore.DeviceInterface{
				sriovPF("pf0", "0", rdmaVF("vf0", "", "mlx5_1", nil)),
			},
			ids:     []string{"mlx5_1:mlx5_1:0000"},
			verbs:   map[string]string{"mlx5_1": "uverbs2"},
			nodes:   []string{"uverbs2"},
			wantErr: []string{"names no RDMA endpoint", `"mlx5_1:mlx5_1:0000"`},
		},
		{
			// The resolution's own refusal names both layouts it tried, so an operator can tell
			// a host with no RDMA from a distribution with a layout this code does not read.
			name:   "a name resolving under neither sysfs layout fails naming both",
			mode:   workercore.DeviceAllocationModeShared,
			ifaces: []workercore.DeviceInterface{wholeFunctionIface("ib0", "0", "mlx5_gone", nil)},
			ids:    []string{"mlx5_gone:mlx5_gone:0000"},
			verbs:  map[string]string{"mlx5_0": "uverbs1"},
			nodes:  []string{"uverbs1"},
			wantErr: []string{
				"resolve the verbs character device",
				sysfsVerbsClassDir,
				sysfsVerbsClassName + `" directory under`,
				filepath.Join(sysfsInfinibandDir, "mlx5_gone"),
			},
		},
		{
			// The sysfs tree resolves the name, but the host carries no node for it: the
			// grant would hand over a token whose device the container cannot open, so the
			// allocation fails naming the path rather than succeeding with less.
			name:   "a resolved endpoint with no device node on the host",
			mode:   workercore.DeviceAllocationModeShared,
			ifaces: []workercore.DeviceInterface{wholeFunctionIface("ib0", "0", "mlx5_0", nil)},
			ids:    []string{"mlx5_0:mlx5_0:0000"},
			verbs:  map[string]string{"mlx5_0": "uverbs1"},
			nodes:  []string{"uverbs0"},
			wantErr: []string{
				"has no verbs device node",
				"uverbs1",
			},
		},
		{
			name:    "an empty grant",
			mode:    workercore.DeviceAllocationModeShared,
			ifaces:  []workercore.DeviceInterface{wholeFunctionIface("ib0", "0", "mlx5_0", nil)},
			ids:     nil,
			verbs:   map[string]string{"mlx5_0": "uverbs1"},
			nodes:   []string{"uverbs1"},
			wantErr: []string{"grants no RDMA device"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newRdmaAllocateFixture(t)
			for name, entry := range c.verbs {
				f.mapVerbs(name, entry)
			}
			for _, node := range c.nodes {
				f.writeNode(node)
			}

			rec := &DevicesReconciler{NodeName: nodeName, Client: nodeFixture(rdmaDevices(nodeName, c.ifaces...))}
			resp, err := rdmaTestServer(t, c.mode, rec).Allocate(context.Background(), allocateRequest(c.ids...))
			require.Error(t, err)
			require.Nil(t, resp)
			for _, want := range c.wantErr {
				assert.Contains(t, err.Error(), want)
			}
		})
	}
}

// TestRDMAServer_Allocate_RefusesARequestWithNoContainer covers the request envelope rather than
// what it carries. The handler reads the first container request, and this is an external gRPC
// boundary where grpc-go does not recover a handler panic: an empty slice would end the whole
// device-manager process, every vendor allocator with it, rather than the one call. Indexing it
// panics, which this case reports as a failure on its own -- no assertion needed for that half.
func TestRDMAServer_Allocate_RefusesARequestWithNoContainer(t *testing.T) {
	const nodeName = "node-rdma-no-container"

	rec := &DevicesReconciler{
		NodeName: nodeName,
		Client:   nodeFixture(rdmaDevices(nodeName, wholeFunctionIface("ib0", "0", "mlx5_0", nil))),
	}

	resp, err := rdmaTestServer(t, workercore.DeviceAllocationModeExclusive, rec).
		Allocate(context.Background(), &AllocateRequest{})

	require.Error(t, err)
	assert.Nil(t, resp)
	assert.Contains(t, err.Error(), "no container requests")
}

// TestRDMAServer_Allocate_NoCrossModeExclusion is the behavioral criterion that no cross-mode
// exclusion was introduced between the two pooled families: a real Allocate on one family's server,
// which must succeed -- an errored Allocate crosses no boundary and proves nothing -- followed by
// the other family's next ListAndWatch advertisement, which must still carry the endpoint's full
// token count, every token Healthy.
//
// This is deliberately an assertion about the advertisement an allocation leaves behind, not about
// the absence of a call: the wrong implementation this guards against is one that counts live
// allocations in process and flips the sibling family's tokens Unhealthy, which would halve the
// node's capacity with nothing to show for it. The watching family's stream is driven for real and
// its next response read after a broadcast, so the case observes what kubelet would observe.
func TestRDMAServer_Allocate_NoCrossModeExclusion(t *testing.T) {
	const nodeName = "node-rdma-cross"

	// wantWatchingTokens is passed in rather than computed from rdmaPoolSizeOf, which would let
	// the assertion agree with the production function by construction and stop discriminating.
	// wantGrantEnv is likewise a literal: the family key the response must carry, named here and
	// not computed by the production mapping.
	runHalf := func(
		t *testing.T, allocating, watching workercore.DeviceAllocationMode, wantGrantEnv string,
		wantWatchingTokens int,
	) {
		t.Helper()

		f := newRdmaAllocateFixture(t)
		f.mapVerbs("mlx5_0", "uverbs1")
		f.writeNode("uverbs1")
		f.writeNode("rdma_cm")

		rec := &DevicesReconciler{NodeName: nodeName, Client: nodeFixture(rdmaDevices(nodeName,
			wholeFunctionIface("ib0", "1", "mlx5_0", nil)))}
		allocatingServer := rdmaTestServer(t, allocating, rec)
		watchingServer := rdmaTestServer(t, watching, rec)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		sent := make(chan *ListAndWatchResponse, 4)
		returned := make(chan error, 1)
		go func() {
			returned <- watchingServer.ListAndWatch(&Empty{}, &fakeListAndWatchStream{ctx: ctx, sent: sent})
		}()
		t.Cleanup(func() {
			select {
			case <-returned:
			case <-time.After(15 * time.Second):
				t.Error("ListAndWatch did not return after its context was canceled")
			}
		})

		// The pre-allocation advertisement is the baseline the next one is judged against.
		select {
		case resp := <-sent:
			require.Len(t, resp.Devices, wantWatchingTokens)
			for _, d := range resp.Devices {
				require.Equal(t, deviceplugin.Healthy, d.Health)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("no initial list and watch response")
		}

		// The allocation crossing the family boundary, for real.
		resp, err := allocatingServer.Allocate(context.Background(), allocateRequest("mlx5_0:mlx5_0:0000"))
		require.NoError(t, err, "the allocation must really succeed: an errored Allocate crosses no boundary")
		require.Equal(t, map[string]string{
			"NCCL_IB_HCA": "=mlx5_0",
			wantGrantEnv:  "mlx5_0",
		}, resp.ContainerResponses[0].Envs)

		// The watching family's next advertisement, pushed by a live-pod sweep broadcast the
		// way a real reconcile would.
		rec.notifiersMutex.Lock()
		rec.lastLivePodUIDs = []string{"pod-live"}
		rec.notifiersMutex.Unlock()
		rec.notifyListeners()

		select {
		case resp := <-sent:
			require.Len(t, resp.Devices, wantWatchingTokens,
				"the endpoint keeps its full token count after the sibling family allocated it")
			for _, d := range resp.Devices {
				require.Equal(t, deviceplugin.Healthy, d.Health,
					"an allocation on the %s family must not withhold the endpoint from the %s family",
					allocating, watching)
			}
		case <-time.After(15 * time.Second):
			t.Fatal("no list and watch response after the allocation")
		}
	}

	// The pair is Exclusive against Shared, which is what the whole-function endpoint serves now
	// that the sliced key is retired. It is a sharper pair than the one it replaces: those two
	// families advertised the same token count, so a half that watched the wrong server saw the
	// number it expected anyway. These two differ, so the count is also evidence of which family
	// was observed.
	t.Run("an exclusive allocation leaves the shared advertisement healthy", func(t *testing.T) {
		runHalf(t, workercore.DeviceAllocationModeExclusive, workercore.DeviceAllocationModeShared,
			"GPUSTACK_RDMA_DEVICES", nodefeature.RDMAEndpointPoolSize)
	})
	t.Run("a shared allocation leaves the exclusive advertisement healthy", func(t *testing.T) {
		runHalf(t, workercore.DeviceAllocationModeShared, workercore.DeviceAllocationModeExclusive,
			"GPUSTACK_RDMA_DEVICES", 1)
	})
}

// TestRDMAServer_Allocate_ReadsCurrentInventory pins that the response is built from the record as
// it stands: the detector correcting an interface's bound RDMA device between two allocations
// changes what the second allocation injects, because nothing was remembered from the first.
func TestRDMAServer_Allocate_ReadsCurrentInventory(t *testing.T) {
	const nodeName = "node-rdma-fresh"

	f := newRdmaAllocateFixture(t)
	f.mapVerbs("mlx5_0", "uverbs1")
	f.mapVerbs("mlx5_9", "uverbs4")
	f.writeNode("uverbs1")
	f.writeNode("uverbs4")
	f.writeNode("rdma_cm")

	devs := rdmaDevices(nodeName, wholeFunctionIface("ib0", "0", "mlx5_0", nil))
	rec := &DevicesReconciler{NodeName: nodeName, Client: nodeFixture(devs)}
	s := rdmaTestServer(t, workercore.DeviceAllocationModeShared, rec)

	first, err := s.Allocate(context.Background(), allocateRequest("mlx5_0:mlx5_0:0000"))
	require.NoError(t, err)
	assert.Equal(t, "=mlx5_0", first.ContainerResponses[0].Envs["NCCL_IB_HCA"])

	// The detector rebinds the interface to another HCA: the old HCA token is now refused
	// and the new HCA token resolves from the updated inventory, because nothing was remembered.
	devs.Spec.Interfaces[0].RDMADevice = "mlx5_9"
	require.NoError(t, rec.Client.Update(context.Background(), devs))

	_, err = s.Allocate(context.Background(), allocateRequest("mlx5_0:mlx5_0:0000"))
	require.Error(t, err)

	second, err := s.Allocate(context.Background(), allocateRequest("mlx5_9:mlx5_9:0000"))
	require.NoError(t, err)
	assert.Equal(t, map[string]string{
		"NCCL_IB_HCA":           "=mlx5_9",
		"GPUSTACK_RDMA_DEVICES": "mlx5_9",
	}, second.ContainerResponses[0].Envs)
	assert.Equal(t,
		[]rdmaDeviceSpec{
			{HostPath: f.nodePath("uverbs4"), ContainerPath: f.nodePath("uverbs4"), Permissions: "rw"},
			{HostPath: f.nodePath("rdma_cm"), ContainerPath: f.nodePath("rdma_cm"), Permissions: "rw"},
		},
		deviceSpecsOf(second.ContainerResponses[0]))
}

// TestRDMAServer_Allocate_WritesNothing pins that an allocation leaves no trace in the record it
// read: the Devices object is byte-identical after an Allocate, and no reservation appears in the
// reconciler. The advertisement's freedom from allocation state is what lets the two pooled
// families draw on the same HCAs, and that freedom rests on nothing being written here.
func TestRDMAServer_Allocate_WritesNothing(t *testing.T) {
	const nodeName = "node-rdma-write"

	f := newRdmaAllocateFixture(t)
	f.mapVerbs("mlx5_0", "uverbs1")
	f.writeNode("uverbs1")
	f.writeNode("rdma_cm")

	devs := rdmaDevices(nodeName, wholeFunctionIface("ib0", "1", "mlx5_0", nil))
	rec := &DevicesReconciler{NodeName: nodeName, Client: nodeFixture(devs)}
	s := rdmaTestServer(t, workercore.DeviceAllocationModeShared, rec)

	_, err := s.Allocate(context.Background(), allocateRequest("mlx5_0:mlx5_0:0000"))
	require.NoError(t, err)

	after := &workercore.Devices{}
	require.NoError(t, rec.Client.Get(context.Background(), ctrlcli.ObjectKey{Name: nodeName}, after))
	assert.Equal(t, devs, after, "the allocation wrote to the record it read")

	rec.reservationsMutex.RLock()
	defer rec.reservationsMutex.RUnlock()
	assert.Empty(t, rec.reservations, "the allocation recorded an in-process reservation")
}

// mountSpecsOf renders the mounts a response carries as comparable plain values: each mount's
// read-only flag and host path, in order.
func mountSpecsOf(ctrResp *ContainerAllocateResponse) []string {
	specs := make([]string, 0, len(ctrResp.Mounts))
	for _, m := range ctrResp.Mounts {
		readOnly := "rw"
		if m.ReadOnly {
			readOnly = "ro"
		}
		specs = append(specs, readOnly+":"+m.HostPath)
	}
	return specs
}

// TestRDMAServer_Allocate_InjectsAscendDriver pins the driver-tree mount as a node fact: an
// inventory naming an Ascend accelerator earns the read-only /usr/local/Ascend/driver mount
// beside the endpoint grant — HIXL and HCCL read it directly and ascend-docker-runtime does not
// mount it in full — while a non-Ascend inventory earns none, and an Ascend inventory on a host
// without the tree earns no mount rather than an error. The Ascend fact is read wherever the
// inventory records it: a spec group, a status group, or the node label.
func TestRDMAServer_Allocate_InjectsAscendDriver(t *testing.T) {
	const nodeName = "node-rdma-ascend"

	cases := []struct {
		name string
		// mutate stands the Ascend fact into the inventory the response is built from.
		mutate func(t *testing.T, devs *workercore.Devices)
		// withTree stands the driver tree on the host; wantMount is the response's answer.
		withTree  bool
		wantMount bool
	}{
		{
			name: "a spec group naming ascend carries the driver tree",
			mutate: func(t *testing.T, devs *workercore.Devices) {
				t.Helper()
				devs.Spec.Groups = []workercore.DevicesGroup{{
					ID:           "910b2",
					Manufacturer: nodefeature.ManufacturerAscend,
					Accelerators: []workercore.Accelerator{{ID: "accel-0", Index: 0}},
				}}
			},
			withTree:  true,
			wantMount: true,
		},
		{
			name: "a status group naming ascend carries the driver tree",
			mutate: func(t *testing.T, devs *workercore.Devices) {
				t.Helper()
				devs.Status.Groups = []workercore.DevicesAllocationGroup{{
					ID:           "910b2",
					Manufacturer: nodefeature.ManufacturerAscend,
				}}
			},
			withTree:  true,
			wantMount: true,
		},
		{
			name: "the node label naming ascend carries the driver tree",
			mutate: func(t *testing.T, devs *workercore.Devices) {
				t.Helper()
				devs.Labels = map[string]string{
					nodefeature.AcceleratableFeatureLabelPrefix + nodefeature.ManufacturerAscend: "true",
				}
			},
			withTree:  true,
			wantMount: true,
		},
		{
			name: "an nvidia inventory carries no driver mount",
			mutate: func(t *testing.T, devs *workercore.Devices) {
				t.Helper()
				devs.Spec.Groups = []workercore.DevicesGroup{{
					ID:           "tesla-t4",
					Manufacturer: nodefeature.ManufacturerNVIDIA,
					Accelerators: []workercore.Accelerator{{ID: "accel-0", Index: 0}},
				}}
			},
			withTree:  true,
			wantMount: false,
		},
		{
			name: "an ascend inventory on a host without the tree carries no mount",
			mutate: func(t *testing.T, devs *workercore.Devices) {
				t.Helper()
				devs.Spec.Groups = []workercore.DevicesGroup{{
					ID:           "910b2",
					Manufacturer: nodefeature.ManufacturerAscend,
					Accelerators: []workercore.Accelerator{{ID: "accel-0", Index: 0}},
				}}
			},
			withTree:  false,
			wantMount: false,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newRdmaAllocateFixture(t)
			f.mapVerbs("mlx5_0", "uverbs1")
			f.writeNode("uverbs1")
			f.writeNode("rdma_cm")

			driverDir := filepath.Join(t.TempDir(), "driver")
			if c.withTree {
				require.NoError(t, os.MkdirAll(driverDir, 0o755))
			}
			origDriver := ascendDriverDir
			ascendDriverDir = driverDir
			t.Cleanup(func() { ascendDriverDir = origDriver })

			devs := rdmaDevices(nodeName, wholeFunctionIface("ib0", "0", "mlx5_0", nil))
			c.mutate(t, devs)
			rec := &DevicesReconciler{NodeName: nodeName, Client: nodeFixture(devs)}

			resp, err := rdmaTestServer(t, workercore.DeviceAllocationModeShared, rec).
				Allocate(context.Background(), allocateRequest("mlx5_0:mlx5_0:0000"))
			require.NoError(t, err)
			require.Len(t, resp.ContainerResponses, 1)

			ctrResp := resp.ContainerResponses[0]
			if c.wantMount {
				assert.Equal(t, []string{"ro:" + driverDir}, mountSpecsOf(ctrResp))
			} else {
				assert.Empty(t, ctrResp.Mounts)
			}
			// The mount rides beside the grant, never instead of it.
			assert.Equal(t, map[string]string{
				"NCCL_IB_HCA":           "=mlx5_0",
				"GPUSTACK_RDMA_DEVICES": "mlx5_0",
			}, ctrResp.Envs)
			assert.NotEmpty(t, deviceSpecsOf(ctrResp))
		})
	}
}

// TestRDMAServer_AdvertisedIDsAllocate closes the loop the rest of this file leaves open: every
// other case hands Allocate an ID written by hand, so both sides of the contract are authored here
// and a numbering that advertised strings the allocation path cannot resolve would pass them all.
// This one takes the IDs the server actually advertises and allocates with them.
//
// It covers the whole pool rather than a sample. The interesting index is not the first -- 0000 is
// the one value the old scheme and the new one agree on -- so a case built from one token would
// have passed before the renumbering as well.
func TestRDMAServer_AdvertisedIDsAllocate(t *testing.T) {
	const nodeName = "node-rdma-roundtrip"

	for _, mode := range rdmaServedModes {
		t.Run(mode.String(), func(t *testing.T) {
			f := newRdmaAllocateFixture(t)
			f.mapVerbs("mlx5_0", "uverbs1")
			f.mapVerbs("mlx5_1", "uverbs2")
			f.writeNode("uverbs1")
			f.writeNode("uverbs2")
			f.writeNode("rdma_cm")

			// One interface of each shape, so every mode has an endpoint to advertise.
			rec := &DevicesReconciler{NodeName: nodeName, Client: nodeFixture(rdmaDevices(nodeName,
				wholeFunctionIface("ib0", "0", "mlx5_0", nil),
				sriovPF("pf0", "0", rdmaVF("vf0", "0", "mlx5_1", nil)),
			))}
			s := rdmaTestServer(t, mode, rec)

			resp, err := s.getListAndWatchResponse(context.Background())
			require.NoError(t, err)
			require.NotEmpty(t, resp.Devices, "mode %s advertises nothing, so nothing is exercised", mode)

			for _, dev := range resp.Devices {
				token, err := ParseResourceToken(dev.ID)
				require.NoError(t, err, "the advertised ID %q does not parse", dev.ID)

				out, err := s.Allocate(context.Background(), allocateRequest(dev.ID))
				require.NoError(t, err, "the advertised ID %q does not allocate", dev.ID)
				require.Len(t, out.ContainerResponses, 1)
				assert.NotEmpty(t, out.ContainerResponses[0].Envs,
					"the grant for %q named no RDMA device", token.Resource)
			}
		})
	}
}

// TestRDMAServer_Allocate_BindsOneSnapshotRevision pins that one response names one revision of
// the record: the inventory is captured once, every granted token resolves against that capture,
// and every verbs node binds through it. The seam is the inventory read itself, deterministic and
// without sleeps or global hooks: the fake client serves a second, different revision to any read
// after the first, so an implementation that builds any part of the response from a second read
// names revision-B facts beside revision-A ones — one endpoint's capture-time device beside the
// other's later one — and the exact per-grant values below report them.
func TestRDMAServer_Allocate_BindsOneSnapshotRevision(t *testing.T) {
	const nodeName = "node-rdma-rev"

	f := newRdmaAllocateFixture(t)
	f.mapVerbs("mlx5_0", "uverbs1")
	f.mapVerbs("rxe0_eth1", "uverbs0")
	f.mapVerbs("mlx5_9", "uverbs4")
	f.writeNode("uverbs0")
	f.writeNode("uverbs1")
	f.writeNode("uverbs4")
	f.writeNode("rdma_cm")

	// Revision A is what the tracker holds: two whole-function interfaces over their own
	// devices. Any read after the first is served revision B, where both were rebound to mlx5_9.
	devs := rdmaDevices(nodeName,
		wholeFunctionIface("ib0", "0", "mlx5_0", nil),
		wholeFunctionIface("eth1", "1", "rxe0_eth1", nil))
	var reads atomic.Int32
	cli := ctrlfake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjects(devs).
		WithInterceptorFuncs(ctrlintercept.Funcs{
			Get: func(
				ctx context.Context, c ctrlcli.WithWatch, key ctrlcli.ObjectKey,
				obj ctrlcli.Object, opts ...ctrlcli.GetOption,
			) error {
				if err := c.Get(ctx, key, obj, opts...); err != nil {
					return err
				}
				if reads.Add(1) > 1 {
					bound := obj.(*workercore.Devices)
					for i := range bound.Spec.Interfaces {
						bound.Spec.Interfaces[i].RDMADevice = "mlx5_9"
					}
				}
				return nil
			},
		}).
		Build()

	rec := &DevicesReconciler{NodeName: nodeName, Client: cli}
	resp, err := rdmaTestServer(t, workercore.DeviceAllocationModeShared, rec).
		Allocate(context.Background(), allocateRequest("mlx5_0:mlx5_0:0000", "rxe0_eth1:rxe0_eth1:0000"))
	require.NoError(t, err)
	require.Len(t, resp.ContainerResponses, 1)

	// The response names revision A end to end, in the sorted order of the granted names:
	// mlx5_0 sorts before rxe0_eth1, each grants its own verbs node, and the connection
	// manager rides along once.
	ctrResp := resp.ContainerResponses[0]
	assert.Equal(t, map[string]string{
		"NCCL_IB_HCA":           "=mlx5_0,rxe0_eth1",
		"GPUSTACK_RDMA_DEVICES": "mlx5_0,rxe0_eth1",
	}, ctrResp.Envs)
	assert.Equal(t,
		[]rdmaDeviceSpec{
			{HostPath: f.nodePath("uverbs1"), ContainerPath: f.nodePath("uverbs1"), Permissions: "rw"},
			{HostPath: f.nodePath("uverbs0"), ContainerPath: f.nodePath("uverbs0"), Permissions: "rw"},
			{HostPath: f.nodePath("rdma_cm"), ContainerPath: f.nodePath("rdma_cm"), Permissions: "rw"},
		},
		deviceSpecsOf(ctrResp))
}

// TestRDMAServer_Allocate_MidConstructionFailureRefusesWholeResponse pins that a grant failing
// after a valid mapping refuses the whole response. The granted names are resolved in sorted
// order, so every case grants two names of one family with the successful one lexically first:
// its verbs device resolves, its node is on the host and its spec is already appended when the
// second name fails. Kubelet receives the error, never a response granting the resolvable
// subset, which would start a container holding half its grant.
func TestRDMAServer_Allocate_MidConstructionFailureRefusesWholeResponse(t *testing.T) {
	const nodeName = "node-rdma-whole"

	cases := []struct {
		name   string
		ifaces []workercore.DeviceInterface
		ids    []string
		// verbs maps each RDMA device name to the sysfs entry resolving it. The case removes
		// the failing name's entry, or the device node its entry resolves to.
		verbs map[string]string
		// nodes are the device nodes the host carries, by entry name.
		nodes []string
		// wantErr holds substrings the diagnostic must carry, every one of them.
		wantErr []string
		// resolvedNodes are the device nodes the successful first mapping produced; the
		// diagnostic names none of them, because none of them was handed out.
		resolvedNodes []string
	}{
		{
			// mlx5_1 resolves and its node is present; mlx5_2 resolves under neither sysfs
			// layout and sorts after mlx5_1, so the refusal lands after a complete mapping.
			name: "a name resolving under neither sysfs layout fails after a valid mapping",
			ifaces: []workercore.DeviceInterface{
				wholeFunctionIface("ib0", "0", "mlx5_1", nil),
				wholeFunctionIface("eth1", "1", "mlx5_2", nil),
			},
			ids:   []string{"mlx5_1:mlx5_1:0000", "mlx5_2:mlx5_2:0000"},
			verbs: map[string]string{"mlx5_1": "uverbs1"},
			nodes: []string{"uverbs1", "rdma_cm"},
			wantErr: []string{
				"resolve the verbs character device",
				"mlx5_2",
			},
			resolvedNodes: []string{"uverbs1"},
		},
		{
			// Both names resolve, but the host carries no node for mlx5_2's entry: the grant
			// would hand over a device the container cannot open, and the refusal lands after
			// mlx5_1's node was already injected.
			name: "a required device node missing from the host fails after a valid mapping",
			ifaces: []workercore.DeviceInterface{
				wholeFunctionIface("ib0", "0", "mlx5_1", nil),
				wholeFunctionIface("eth1", "1", "mlx5_2", nil),
			},
			ids:   []string{"mlx5_1:mlx5_1:0000", "mlx5_2:mlx5_2:0000"},
			verbs: map[string]string{"mlx5_1": "uverbs1", "mlx5_2": "uverbs2"},
			nodes: []string{"uverbs1", "rdma_cm"},
			wantErr: []string{
				"has no verbs device node",
				"mlx5_2",
				"uverbs2",
			},
			resolvedNodes: []string{"uverbs1"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newRdmaAllocateFixture(t)
			for name, entry := range c.verbs {
				f.mapVerbs(name, entry)
			}
			for _, node := range c.nodes {
				f.writeNode(node)
			}

			rec := &DevicesReconciler{NodeName: nodeName, Client: nodeFixture(rdmaDevices(nodeName, c.ifaces...))}
			resp, err := rdmaTestServer(t, workercore.DeviceAllocationModeShared, rec).
				Allocate(context.Background(), allocateRequest(c.ids...))

			require.Error(t, err)
			require.Nil(t, resp, "a partial response escaped for a grant refused after a valid mapping")
			for _, want := range c.wantErr {
				assert.Contains(t, err.Error(), want)
			}
			for _, node := range c.resolvedNodes {
				assert.NotContains(t, err.Error(), f.nodePath(node),
					"the error is about the failing grant, and no resolved device was handed out either")
			}
		})
	}
}

// TestRDMAServer_Allocate_InFlightRevisionPublication pins the publication boundary on the
// allocation path. Revision A is read, the store publishes B while that request is still in
// flight, and the observable response is entirely A — the granted endpoints' HCAs, the
// environment naming them and the verbs nodes they resolve to — while the next request is served
// entirely B. The boundary is the read, not a point inside endpoint iteration, and no read count
// is asserted: the exact outputs are.
func TestRDMAServer_Allocate_InFlightRevisionPublication(t *testing.T) {
	const nodeName = "node-rdma-publish-alloc"

	f := newRdmaAllocateFixture(t)
	f.mapVerbs("mlx5_0", "uverbs1")
	f.mapVerbs("rxe0_eth1", "uverbs0")
	f.mapVerbs("mlx5_9", "uverbs4")
	f.writeNode("uverbs0")
	f.writeNode("uverbs1")
	f.writeNode("uverbs4")
	f.writeNode("rdma_cm")

	// Revision A binds each interface to its own device; revision B rebinds ib0 to mlx5_9 and
	// leaves eth1 alone, so the two revisions answer the same grant differently.
	revA := rdmaDevices(nodeName,
		wholeFunctionIface("ib0", "0", "mlx5_0", nil),
		wholeFunctionIface("eth1", "1", "rxe0_eth1", nil))
	revB := rdmaDevices(nodeName,
		wholeFunctionIface("ib0", "0", "mlx5_9", nil),
		wholeFunctionIface("eth1", "1", "rxe0_eth1", nil))
	rec := &DevicesReconciler{NodeName: nodeName, Client: rdmaPublicationClient(t, revA, revB)}
	s := rdmaTestServer(t, workercore.DeviceAllocationModeShared, rec)

	rounds := []struct {
		name      string
		ids       []string
		wantEnvs  map[string]string
		wantNodes []string
	}{
		{
			name: "the in-flight request completes entirely on its read revision",
			ids:  []string{"mlx5_0:mlx5_0:0000", "rxe0_eth1:rxe0_eth1:0000"},
			wantEnvs: map[string]string{
				"NCCL_IB_HCA":           "=mlx5_0,rxe0_eth1",
				"GPUSTACK_RDMA_DEVICES": "mlx5_0,rxe0_eth1",
			},
			wantNodes: []string{"uverbs1", "uverbs0", "rdma_cm"},
		},
		{
			name: "the next request is served the published revision",
			ids:  []string{"mlx5_9:mlx5_9:0000", "rxe0_eth1:rxe0_eth1:0000"},
			wantEnvs: map[string]string{
				"NCCL_IB_HCA":           "=mlx5_9,rxe0_eth1",
				"GPUSTACK_RDMA_DEVICES": "mlx5_9,rxe0_eth1",
			},
			wantNodes: []string{"uverbs4", "uverbs0", "rdma_cm"},
		},
	}
	for _, round := range rounds {
		t.Run(round.name, func(t *testing.T) {
			resp, err := s.Allocate(context.Background(), allocateRequest(round.ids...))
			require.NoError(t, err)
			require.Len(t, resp.ContainerResponses, 1)

			ctrResp := resp.ContainerResponses[0]
			assert.Equal(t, round.wantEnvs, ctrResp.Envs)

			// Full DeviceSpec values, spelled out per field and asserted one field at a time:
			// NewDevice derives both paths from the one node, so the container path must
			// equal the host path and the permission must be the "rw" grant.
			wantSpecs := make([]*deviceplugin.DeviceSpec, 0, len(round.wantNodes))
			for _, node := range round.wantNodes {
				wantSpecs = append(wantSpecs, &deviceplugin.DeviceSpec{
					HostPath:      f.nodePath(node),
					ContainerPath: f.nodePath(node),
					Permissions:   "rw",
				})
			}
			require.Len(t, ctrResp.Devices, len(wantSpecs))
			for i := range wantSpecs {
				assert.Equal(t, wantSpecs[i].HostPath, ctrResp.Devices[i].HostPath, "device %d host path", i)
				assert.Equal(t, wantSpecs[i].ContainerPath, ctrResp.Devices[i].ContainerPath, "device %d container path", i)
				assert.Equal(t, wantSpecs[i].Permissions, ctrResp.Devices[i].Permissions, "device %d permissions", i)
			}
		})
	}
	// Revision B no longer carries mlx5_0, so requesting the revision-A token is refused.
	_, err := s.Allocate(context.Background(), allocateRequest("mlx5_0:mlx5_0:0000"))
	require.Error(t, err)
}

// TestRDMAServer_Allocate_MixedFamilyResponsesCarryTheUnifiedKey pins that each family's response
// names the one plain variable beside the NCCL one, and injects its granted HCA's device node and
// the connection manager as complete DeviceSpecs: kubelet receives independent responses from the
// three servers, every one of them keyed GPUSTACK_RDMA_DEVICES, and none of them may carry another
// family's device. This pins response construction only -- it proves nothing about how kubelet
// unions mixed responses or how a consumer reads the variables at run time.
func TestRDMAServer_Allocate_MixedFamilyResponsesCarryTheUnifiedKey(t *testing.T) {
	const nodeName = "node-rdma-mixed"

	f := newRdmaAllocateFixture(t)
	f.mapVerbs("mlx5_0", "uverbs0")
	f.mapVerbs("mlx5_1", "uverbs1")
	f.writeNode("uverbs0")
	f.writeNode("uverbs1")
	f.writeNode("rdma_cm")

	// One record carrying an interface of each shape, so all three families can allocate from
	// the same inventory independently.
	rec := &DevicesReconciler{NodeName: nodeName, Client: nodeFixture(rdmaDevices(nodeName,
		wholeFunctionIface("ib0", "0", "mlx5_0", nil),
		sriovPF("pf0", "0", rdmaVF("vf0", "0", "mlx5_1", nil)),
	))}

	cases := []struct {
		name     string
		mode     workercore.DeviceAllocationMode
		id       string
		wantEnvs map[string]string
		// wantNodes are the device nodes the response injects, in order: the family's granted
		// HCA's node and the node-level connection manager.
		wantNodes []string
	}{
		{
			name: "the exclusive family names the unified key",
			mode: workercore.DeviceAllocationModeExclusive,
			id:   "mlx5_0:mlx5_0:0000",
			wantEnvs: map[string]string{
				"NCCL_IB_HCA":           "=mlx5_0",
				"GPUSTACK_RDMA_DEVICES": "mlx5_0",
			},
			wantNodes: []string{"uverbs0", "rdma_cm"},
		},
		{
			name: "the shared family names the unified key",
			mode: workercore.DeviceAllocationModeShared,
			id:   "mlx5_0:mlx5_0:0000",
			wantEnvs: map[string]string{
				"NCCL_IB_HCA":           "=mlx5_0",
				"GPUSTACK_RDMA_DEVICES": "mlx5_0",
			},
			wantNodes: []string{"uverbs0", "rdma_cm"},
		},
		{
			name: "the partitioned family names the unified key",
			mode: workercore.DeviceAllocationModePartitioned,
			id:   "mlx5_1:mlx5_1:0000",
			wantEnvs: map[string]string{
				"NCCL_IB_HCA":           "=mlx5_1",
				"GPUSTACK_RDMA_DEVICES": "mlx5_1",
			},
			wantNodes: []string{"uverbs1", "rdma_cm"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			resp, err := rdmaTestServer(t, c.mode, rec).Allocate(context.Background(), allocateRequest(c.id))
			require.NoError(t, err)
			require.Len(t, resp.ContainerResponses, 1)
			ctrResp := resp.ContainerResponses[0]
			assert.Equal(t, c.wantEnvs, ctrResp.Envs)

			want := make([]rdmaDeviceSpec, 0, len(c.wantNodes))
			for _, node := range c.wantNodes {
				want = append(want, rdmaDeviceSpec{
					HostPath:      f.nodePath(node),
					ContainerPath: f.nodePath(node),
					Permissions:   "rw",
				})
			}
			assert.Equal(t, want, deviceSpecsOf(ctrResp))
		})
	}
}

// TestRDMAServer_Allocate_PortPinnedEnv pins the environment under a selection that pins a
// port: the plain variable always carries the bare HCA names, while the NCCL filter names each
// granted HCA with the pinned port as its suffix, so NCCL opens the port the policy selected
// rather than any port of the adapter. A grant fully withheld under the pinned port still earns
// both variables empty, the port suffix never appearing on nothing.
func TestRDMAServer_Allocate_PortPinnedEnv(t *testing.T) {
	const nodeName = "node-rdma-port-env"

	t.Run("grants carry the pinned port only in the NCCL filter", func(t *testing.T) {
		f := newRdmaAllocateFixture(t)
		f.mapVerbs("mlx5_0", "uverbs0")
		f.mapVerbs("mlx5_1", "uverbs1")
		f.writeNode("uverbs0")
		f.writeNode("uverbs1")
		f.writeNode("rdma_cm")

		rec := &DevicesReconciler{NodeName: nodeName, Client: nodeFixture(rdmaDevices(nodeName,
			wholeFunctionIface("ib0", "0", "mlx5_0", nil),
			wholeFunctionIface("eth1", "1", "mlx5_1", nil),
		))}
		rec.applyRDMASelection(RDMAPolicyResolution{
			Status:   RDMAPolicyResolutionPolicy,
			Selected: []string{"mlx5_0", "mlx5_1"},
			Port:     ptr.To(int32(1)),
		})

		resp, err := rdmaTestServer(t, workercore.DeviceAllocationModeShared, rec).
			Allocate(context.Background(), allocateRequest("mlx5_0:mlx5_0:0000", "mlx5_1:mlx5_1:0000"))
		require.NoError(t, err)
		require.Len(t, resp.ContainerResponses, 1)

		ctrResp := resp.ContainerResponses[0]
		assert.Equal(t, map[string]string{
			"NCCL_IB_HCA":           "=mlx5_0:1,mlx5_1:1",
			"GPUSTACK_RDMA_DEVICES": "mlx5_0,mlx5_1",
		}, ctrResp.Envs, "the plain key stays bare; only the NCCL filter names the port")
	})

	t.Run("a grant withheld under the pinned port carries both variables empty", func(t *testing.T) {
		f := newRdmaAllocateFixture(t)
		f.mapVerbs("mlx5_0", "uverbs0")
		f.mapVerbs("mlx5_1", "uverbs1")
		f.writeNode("uverbs0")
		f.writeNode("uverbs1")
		f.writeNode("rdma_cm")

		rec := &DevicesReconciler{NodeName: nodeName, Client: nodeFixture(rdmaDevices(nodeName,
			wholeFunctionIface("ib0", "0", "mlx5_0", nil),
			wholeFunctionIface("eth1", "1", "mlx5_1", nil),
		))}
		rec.applyRDMASelection(RDMAPolicyResolution{
			Status:   RDMAPolicyResolutionPolicy,
			Selected: []string{"mlx5_1"},
			Port:     ptr.To(int32(1)),
		})

		resp, err := rdmaTestServer(t, workercore.DeviceAllocationModeShared, rec).
			Allocate(context.Background(), allocateRequest("mlx5_0:mlx5_0:0000"))
		require.NoError(t, err)
		require.Len(t, resp.ContainerResponses, 1)

		ctrResp := resp.ContainerResponses[0]
		assert.Equal(t, map[string]string{
			"NCCL_IB_HCA":           "",
			"GPUSTACK_RDMA_DEVICES": "",
		}, ctrResp.Envs)
		assert.Empty(t, deviceSpecsOf(ctrResp), "a withheld grant injects no device node")
	})
}

// TestRDMAServer_Allocate_SelectionPolicyFiltering pins that a grant resolves only through the
// active selection: an HCA the policy withholds — unselected or externally owned — injects no
// device node and carries no name, and a grant whose every endpoint is withheld is answered with
// the variables carried empty and no device nodes at all, not even the node-level connection
// manager. kubelet offered the token before the policy landed; the empty response is what keeps
// the container from starting on hardware the node no longer serves.
func TestRDMAServer_Allocate_SelectionPolicyFiltering(t *testing.T) {
	const nodeName = "node-rdma-policy"

	cases := []struct {
		name string
		// selected is the active selection the reconciler carries when the request lands.
		selected []string
		ids      []string
		// wantEnvs is the complete environment of the response.
		wantEnvs map[string]string
		// wantNodes are the injected device nodes, in order; none for a withheld grant.
		wantNodes []string
	}{
		{
			name:     "a grant of nothing but an unselected HCA carries the variables empty",
			selected: []string{"mlx5_1"},
			ids:      []string{"mlx5_0:mlx5_0:0000"},
			wantEnvs: map[string]string{
				"NCCL_IB_HCA":           "",
				"GPUSTACK_RDMA_DEVICES": "",
			},
			wantNodes: nil,
		},
		{
			// Both endpoints are granted, but only mlx5_1 is selected: mlx5_0's name and its
			// node are withheld, and the surviving grant is the selected HCA alone.
			name:     "a grant spanning a selected and an unselected HCA carries the selected one",
			selected: []string{"mlx5_1"},
			ids:      []string{"mlx5_0:mlx5_0:0000", "mlx5_1:mlx5_1:0000"},
			wantEnvs: map[string]string{
				"NCCL_IB_HCA":           "=mlx5_1",
				"GPUSTACK_RDMA_DEVICES": "mlx5_1",
			},
			wantNodes: []string{"uverbs1", "rdma_cm"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newRdmaAllocateFixture(t)
			f.mapVerbs("mlx5_0", "uverbs0")
			f.mapVerbs("mlx5_1", "uverbs1")
			f.writeNode("uverbs0")
			f.writeNode("uverbs1")
			f.writeNode("rdma_cm")

			rec := &DevicesReconciler{NodeName: nodeName, Client: nodeFixture(rdmaDevices(nodeName,
				wholeFunctionIface("ib0", "0", "mlx5_0", nil),
				wholeFunctionIface("eth1", "1", "mlx5_1", nil),
			))}
			rec.applyRDMASelection(RDMAPolicyResolution{
				Status:   RDMAPolicyResolutionPolicy,
				Selected: c.selected,
			})

			resp, err := rdmaTestServer(t, workercore.DeviceAllocationModeShared, rec).
				Allocate(context.Background(), allocateRequest(c.ids...))
			require.NoError(t, err)
			require.Len(t, resp.ContainerResponses, 1)

			ctrResp := resp.ContainerResponses[0]
			assert.Equal(t, c.wantEnvs, ctrResp.Envs)

			want := make([]rdmaDeviceSpec, 0, len(c.wantNodes))
			for _, node := range c.wantNodes {
				want = append(want, rdmaDeviceSpec{
					HostPath:      f.nodePath(node),
					ContainerPath: f.nodePath(node),
					Permissions:   "rw",
				})
			}
			assert.Equal(t, want, deviceSpecsOf(ctrResp))
		})
	}
}

func TestRDMAServer_Allocate_StableAcrossNetdevRemoval(t *testing.T) {
	const nodeName = "node-rdma-netdev-removal-alloc"

	f := newRdmaAllocateFixture(t)
	f.mapVerbs("hrn5_0", "uverbs0")
	f.writeNode("uverbs0")
	f.writeNode("rdma_cm")

	inv := &device.RDMASnapshot{
		Complete: true,
		Revision: "rev-ub",
		Devices: []device.RDMADevice{{
			Name:           "hrn5_0",
			Owner:          device.RDMADeviceOwnerGPUStack,
			AllocationUnit: "00015",
			NumaAffinity:   "0",
			Ports: []device.RDMAPort{{
				Number:        1,
				State:         "ACTIVE",
				PhysicalState: "LinkUp",
			}},
		}},
	}
	devs := rdmaDevices(nodeName,
		wholeFunctionIface("ens0f0", "0", "hrn5_0", &workercore.DeviceInterfaceLink{State: workercore.DeviceInterfaceLinkStateOK}),
	)
	rec := &DevicesReconciler{
		NodeName:               nodeName,
		Client:                 nodeFixture(devs),
		RDMAInterfaceInventory: func() *device.RDMASnapshot { return inv },
	}
	srv := rdmaTestServer(t, workercore.DeviceAllocationModeExclusive, rec)

	lwBefore, err := srv.getListAndWatchResponse(context.Background())
	require.NoError(t, err)
	require.Len(t, lwBefore.Devices, 1)
	tokenID := lwBefore.Devices[0].ID
	assert.Equal(t, "hrn5_0:hrn5_0:0000", tokenID)

	allocBefore, err := srv.Allocate(context.Background(), allocateRequest(tokenID))
	require.NoError(t, err)
	assert.Equal(t, map[string]string{
		"NCCL_IB_HCA":           "=hrn5_0",
		"GPUSTACK_RDMA_DEVICES": "hrn5_0",
	}, allocBefore.ContainerResponses[0].Envs)

	// Simulate external ub-host-device-cni moving ens0f0 into a Pod netns.
	devs.Spec.Interfaces = nil
	require.NoError(t, rec.Client.Update(context.Background(), devs))

	lwAfter, err := srv.getListAndWatchResponse(context.Background())
	require.NoError(t, err)
	require.Len(t, lwAfter.Devices, 1)
	assert.Equal(t, tokenID, lwAfter.Devices[0].ID)

	allocAfter, err := srv.Allocate(context.Background(), allocateRequest(tokenID))
	require.NoError(t, err)
	assert.Equal(t, map[string]string{
		"NCCL_IB_HCA":           "=hrn5_0",
		"GPUSTACK_RDMA_DEVICES": "hrn5_0",
	}, allocAfter.ContainerResponses[0].Envs)
	assert.Equal(t, []rdmaDeviceSpec{
		{HostPath: f.nodePath("uverbs0"), ContainerPath: f.nodePath("uverbs0"), Permissions: "rw"},
		{HostPath: f.nodePath("rdma_cm"), ContainerPath: f.nodePath("rdma_cm"), Permissions: "rw"},
	}, deviceSpecsOf(allocAfter.ContainerResponses[0]))
}

func TestRDMAServer_NetdevFreeSRIOVVFRoundTrip(t *testing.T) {
	const nodeName = "node-rdma-netdev-free-vf"

	f := newRdmaAllocateFixture(t)
	f.mapVerbs("mlx5_1", "uverbs2")
	f.writeNode("uverbs2")
	f.writeNode("rdma_cm")

	inv := &device.RDMASnapshot{
		Complete: true,
		Revision: "rev-vf",
		Devices: []device.RDMADevice{{
			Name:            "mlx5_1",
			Owner:           device.RDMADeviceOwnerGPUStack,
			PciBusID:        "0000:20:00.1",
			ParentPciBusID:  "0000:20:00.0",
			VirtualFunction: true,
			NumaAffinity:    "1",
			Ports: []device.RDMAPort{{
				Number:        1,
				State:         "ACTIVE",
				PhysicalState: "LinkUp",
			}},
		}},
	}
	rec := &DevicesReconciler{
		NodeName:               nodeName,
		Client:                 nodeFixture(rdmaDevices(nodeName)),
		RDMAInterfaceInventory: func() *device.RDMASnapshot { return inv },
	}
	srv := rdmaTestServer(t, workercore.DeviceAllocationModePartitioned, rec)

	lwResp, err := srv.getListAndWatchResponse(context.Background())
	require.NoError(t, err)
	require.Len(t, lwResp.Devices, 1)
	tokenID := lwResp.Devices[0].ID
	assert.Equal(t, "mlx5_1:mlx5_1:0000", tokenID)

	tok, err := ParseResourceToken(tokenID)
	require.NoError(t, err)
	assert.Equal(t, Resource{Group: "mlx5_1", Device: "mlx5_1"}, tok.Resource)
	assert.Equal(t, tokenID, tok.String())

	prefResp, err := srv.GetPreferredAllocation(context.Background(), &PreferredAllocationRequest{
		ContainerRequests: []*ContainerPreferredAllocationRequest{{
			AvailableDeviceIDs: []string{tokenID},
			AllocationSize:     1,
		}},
	})
	require.NoError(t, err)
	assert.Equal(t, []string{tokenID}, prefResp.ContainerResponses[0].DeviceIDs)

	allocResp, err := srv.Allocate(context.Background(), allocateRequest(tokenID))
	require.NoError(t, err)
	ctr := allocResp.ContainerResponses[0]
	assert.Equal(t, map[string]string{
		"NCCL_IB_HCA":           "=mlx5_1",
		"GPUSTACK_RDMA_DEVICES": "mlx5_1",
	}, ctr.Envs)
	assert.Equal(t, []rdmaDeviceSpec{
		{HostPath: f.nodePath("uverbs2"), ContainerPath: f.nodePath("uverbs2"), Permissions: "rw"},
		{HostPath: f.nodePath("rdma_cm"), ContainerPath: f.nodePath("rdma_cm"), Permissions: "rw"},
	}, deviceSpecsOf(ctr))
}

func TestRDMAServer_Allocate_UBDriverInjection(t *testing.T) {
	const nodeName = "node-rdma-ub-mixed"

	cases := []struct {
		name         string
		ids          []string
		ascendNode   bool
		nilHostFS    bool
		populateHost func(t *testing.T, root string)
		wantMounts   []string
		wantEnvs     map[string]string
	}{
		{
			name: "allocating mlx5 on mixed node mounts zero hrn5 files",
			ids:  []string{"mlx5_0:mlx5_0:0000"},
			populateHost: func(t *testing.T, root string) {
				writeHostFile(t, root, "/etc/libibverbs.d/hrn5.driver", "driver hrn5\n")
				writeHostFile(t, root, "/usr/lib64/libhrn5.so.1", "elf")
				symlinkHostPath(t, root, "/usr/lib64/libhrn5.so", "libhrn5.so.1")
			},
			wantMounts: nil,
			wantEnvs: map[string]string{
				"NCCL_IB_HCA":           "=mlx5_0",
				"GPUSTACK_RDMA_DEVICES": "mlx5_0",
			},
		},
		{
			name: "allocating hrn5 mounts verified hrn5 files read-only without ASCEND_RDMA_DEVICES",
			ids:  []string{"hrn5_0:hrn5_0:0000"},
			populateHost: func(t *testing.T, root string) {
				writeHostFile(t, root, "/etc/libibverbs.d/hrn5.driver", "driver hrn5\n")
				writeHostFile(t, root, "/usr/lib64/libibverbs/libhrn5-rdmav34.so", "elf")
				writeHostFile(t, root, "/usr/lib64/libhrn5.so.1", "elf")
				symlinkHostPath(t, root, "/usr/lib64/libhrn5.so", "libhrn5.so.1")
				writeHostFile(t, root, "/usr/lib64/libibv_extend.so.4.2.0", "elf")
				symlinkHostPath(t, root, "/usr/lib64/libibv_extend.so.4", "libibv_extend.so.4.2.0")
				symlinkHostPath(t, root, "/usr/lib64/libibv_extend.so", "libibv_extend.so.4")
				writeHostFile(t, root, "/usr/lib64/libc_sec.so", "elf")
			},
			wantMounts: []string{
				"ro:/etc/libibverbs.d/hrn5.driver",
				"ro:/usr/lib64/libibverbs/libhrn5-rdmav34.so",
				"ro:/usr/lib64/libhrn5.so",
				"ro:/usr/lib64/libhrn5.so.1",
				"ro:/usr/lib64/libibv_extend.so",
				"ro:/usr/lib64/libibv_extend.so.4",
				"ro:/usr/lib64/libibv_extend.so.4.2.0",
				"ro:/usr/lib64/libc_sec.so",
			},
			wantEnvs: map[string]string{
				"NCCL_IB_HCA":           "=hrn5_0",
				"GPUSTACK_RDMA_DEVICES": "hrn5_0",
			},
		},
		{
			name:       "allocating multiple hrn5 HCAs on Ascend node deduplicates mounts alongside Ascend driver",
			ids:        []string{"hrn5_0:hrn5_0:0000", "hrn5_1:hrn5_1:0000"},
			ascendNode: true,
			populateHost: func(t *testing.T, root string) {
				writeHostFile(t, root, "/etc/libibverbs.d/hrn5.driver", "driver hrn5\n")
				writeHostFile(t, root, "/usr/lib64/libhrn5.so.1", "elf")
			},
			wantMounts: []string{
				"ro:ASCEND_DRIVER",
				"ro:/etc/libibverbs.d/hrn5.driver",
				"ro:/usr/lib64/libhrn5.so.1",
			},
			wantEnvs: map[string]string{
				"NCCL_IB_HCA":           "=hrn5_0,hrn5_1",
				"GPUSTACK_RDMA_DEVICES": "hrn5_0,hrn5_1",
			},
		},
		{
			name:         "missing host library files degrade cleanly without failing Allocate",
			ids:          []string{"hrn5_0:hrn5_0:0000"},
			populateHost: func(*testing.T, string) {},
			wantMounts:   nil,
			wantEnvs: map[string]string{
				"NCCL_IB_HCA":           "=hrn5_0",
				"GPUSTACK_RDMA_DEVICES": "hrn5_0",
			},
		},
		{
			name:       "nil hostFS degrades cleanly without failing Allocate",
			ids:        []string{"hrn5_0:hrn5_0:0000"},
			nilHostFS:  true,
			wantMounts: nil,
			wantEnvs: map[string]string{
				"NCCL_IB_HCA":           "=hrn5_0",
				"GPUSTACK_RDMA_DEVICES": "hrn5_0",
			},
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newRdmaAllocateFixture(t)
			f.mapVerbs("hrn5_0", "uverbs0")
			f.mapVerbs("hrn5_1", "uverbs1")
			f.mapVerbs("mlx5_0", "uverbs2")
			addRDMADeviceHardwareID(f.sysfs, "hrn5_0", "devices/ub0/00015", "0xcc08\n", "0x8200\n", "0x0200\n")
			addRDMADeviceHardwareID(f.sysfs, "hrn5_1", "devices/ub0/00016", "0xCC08\n", "8200\n", "")
			addRDMADeviceHardwareID(f.sysfs, "mlx5_0", "devices/pci0/0000:02:00.0", "0x15b3\n", "0x1017\n", "")
			f.writeNode("uverbs0")
			f.writeNode("uverbs1")
			f.writeNode("uverbs2")
			f.writeNode("rdma_cm")

			driverDir := filepath.Join(t.TempDir(), "driver")
			if c.ascendNode {
				require.NoError(t, os.MkdirAll(driverDir, 0o755))
			}
			origDriver := ascendDriverDir
			ascendDriverDir = driverDir
			t.Cleanup(func() { ascendDriverDir = origDriver })

			var hfs *hostfs.ReadOnlyHostFS
			if !c.nilHostFS {
				root, opened := newTestHostRootFS(t)
				hfs = opened
				if c.populateHost != nil {
					c.populateHost(t, root)
				}
			}

			devs := rdmaDevices(nodeName,
				wholeFunctionIface("ens0f0", "0", "hrn5_0", nil),
				wholeFunctionIface("ens0f1", "0", "hrn5_1", nil),
				wholeFunctionIface("ib0", "1", "mlx5_0", nil),
			)
			if c.ascendNode {
				devs.Spec.Groups = []workercore.DevicesGroup{{
					ID:           "950",
					Manufacturer: nodefeature.ManufacturerAscend,
					Accelerators: []workercore.Accelerator{{ID: "accel-0", Index: 0}},
				}}
			}
			rec := &DevicesReconciler{NodeName: nodeName, Client: nodeFixture(devs)}
			srv, err := NewRDMAServer(logr.Discard(), workercore.DeviceAllocationModeShared, rec, WithRDMAHostFS(hfs))
			require.NoError(t, err)
			rdmaSrv, ok := srv.(*rdmaServer)
			require.True(t, ok)

			resp, err := rdmaSrv.Allocate(context.Background(), allocateRequest(c.ids...))
			require.NoError(t, err)
			require.Len(t, resp.ContainerResponses, 1)

			ctr := resp.ContainerResponses[0]
			assert.Equal(t, c.wantEnvs, ctr.Envs)
			assert.NotContains(t, ctr.Envs, "ASCEND_RDMA_DEVICES")

			wantMounts := make([]string, 0, len(c.wantMounts))
			for _, m := range c.wantMounts {
				if m == "ro:ASCEND_DRIVER" {
					wantMounts = append(wantMounts, "ro:"+driverDir)
					continue
				}
				wantMounts = append(wantMounts, m)
			}
			if len(wantMounts) == 0 {
				assert.Empty(t, ctr.Mounts)
			} else {
				assert.Equal(t, wantMounts, mountSpecsOf(ctr))
			}
		})
	}
}
