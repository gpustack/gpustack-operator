package worker

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	storagev1 "k8s.io/api/storage/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	kmeta "k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	kschema "k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	kvalidation "k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/client-go/rest"
	ctrlrecord "k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	ctrlevent "sigs.k8s.io/controller-runtime/pkg/event"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	ctrlreconcile "sigs.k8s.io/controller-runtime/pkg/reconcile"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"
	kueuepod "sigs.k8s.io/kueue/pkg/controller/jobs/pod"
	kueuepodconst "sigs.k8s.io/kueue/pkg/controller/jobs/pod/constants"

	gpustack "gpustack.ai/gpustack/api/v1"
	worker "gpustack.ai/gpustack/api/worker/v1"
	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/controller"
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/deviceplugin"
	"gpustack.ai/gpustack/pkg/kubeclients/kubernetes/scheme"
	"gpustack.ai/gpustack/pkg/kubediscovery"
	"gpustack.ai/gpustack/pkg/kubemeta"
	"gpustack.ai/gpustack/pkg/manager"
	"gpustack.ai/gpustack/pkg/modelforger"
	"gpustack.ai/gpustack/pkg/modelkernelkey"
	"gpustack.ai/gpustack/pkg/modelmanager/registryexport"
	"gpustack.ai/gpustack/pkg/modelstore"
	"gpustack.ai/gpustack/pkg/nodefeature"
	"gpustack.ai/gpustack/pkg/setting/settingtest"
	"gpustack.ai/gpustack/pkg/system"
	"gpustack.ai/gpustack/pkg/worker/kuberess"
	"gpustack.ai/gpustack/pkg/worker/runtimecontrol"
	"gpustack.ai/gpustack/pkg/worker/settings"
)

func buildTestKernelKey(t *testing.T, opFamily string, hiddenSize int64) string {
	t.Helper()
	key, err := modelkernelkey.Build(modelkernelkey.BuildSpec{
		Engine:        "vLLM",
		EngineVersion: "0.19.0",
		Manufacturer:  nodefeature.ManufacturerNVIDIA,
		Arch:          "sm_90a",
		OpFamily:      opFamily,
		ConstAxes:     map[string]int64{"hidden_size": hiddenSize},
		InputDtypes:   []string{"bfloat16", "bfloat16"},
		OutputDtypes:  []string{"bfloat16"},
	})
	require.NoError(t, err)
	raw, err := key.Format()
	require.NoError(t, err)
	return raw
}

func newForgerTestNode(name string) *core.Node {
	labels := nodefeature.ConstructAcceleratableNodeLabels(device.DevicesGroupList{
		{
			ID:                "h20",
			Manufacturer:      nodefeature.ManufacturerNVIDIA,
			Name:              "NVIDIA-H20",
			Memory:            98304,
			Cores:             16896,
			Family:            "Hopper",
			ComputeCapability: "9.0a",
			Accelerators:      []device.Accelerator{{ID: "0"}},
		},
	})
	labels["kubernetes.io/hostname"] = name
	labels["gpustack.ai/managed"] = "true"
	labels["node.gpustack.ai/pool"] = "h20-8x"
	labels["kueue.gpustack.ai/flavor"] = "h20-8x"
	labels[ModelManagerRegisteredLabel] = "true"
	return &core.Node{
		ObjectMeta: meta.ObjectMeta{
			Name:   name,
			Labels: labels,
		},
	}
}

func newForgerTestDeployment(mutate ...func(*workercore.ModelDeployment)) *workercore.ModelDeployment {
	md := newKernelTestDeployment(func(d *workercore.ModelDeployment) {
		d.Name = "qwen-pd"
		d.UID = "md-qwen-pd-uid"
		d.Generation = 1
		d.Spec.Roles[0].Name = "decode"
		d.Spec.Roles[0].Replicas = 2
	})
	for _, fn := range mutate {
		fn(md)
	}
	return md
}

func newTestModelDeploymentForger(mutate ...func(*workercore.ModelDeploymentForger)) *workercore.ModelDeploymentForger {
	mdf := &workercore.ModelDeploymentForger{
		ObjectMeta: meta.ObjectMeta{
			Namespace:  "team-a",
			Name:       "qwen-decode-forger",
			UID:        "mdf-uid-1",
			Generation: 1,
		},
		Spec: workercore.ModelDeploymentForgerSpec{
			TargetRef: core.LocalObjectReference{Name: "qwen-pd"},
			Mode:      workercore.ModelDeploymentForgerModeActive,
			Roles: []workercore.ModelDeploymentForgerRoleSpec{
				{
					Name:                    "decode",
					MaxKernelsPerGeneration: 4,
					MinSpeedupRatio:         "1.05",
				},
			},
			Probe: workercore.ModelDeploymentForgerProbeSpec{
				Steps:             4,
				CooldownSeconds:   600,
				MinActiveRequests: ptr.To[int32](1),
			},
			Sandbox: workercore.ModelDeploymentForgerSandboxSpec{
				RunnerMode:            workercore.ModelDeploymentForgerRunnerModeMock,
				ActiveDeadlineSeconds: 1800,
			},
			Rollout: workercore.ModelDeploymentForgerRolloutSpec{
				MaxRetainedGenerations: 1,
				FailureTimeoutSeconds:  600,
			},
		},
	}
	for _, fn := range mutate {
		fn(mdf)
	}
	return mdf
}

func newForgerTestFakeClient(objs ...ctrlcli.Object) ctrlcli.Client {
	var seq atomic.Int64
	v1AT := newRenderAcceleratorType()
	v1alpha1AT := (*workercore.AcceleratorType)(v1AT.DeepCopy())
	v1alpha1AT.TypeMeta = meta.TypeMeta{}
	all := make([]ctrlcli.Object, 0, 5+len(objs))
	all = append(all,
		v1AT,
		v1alpha1AT,
		&nodev1.RuntimeClass{ObjectMeta: meta.ObjectMeta{Name: "nvidia"}, Handler: "nvidia"},
		&storagev1.CSIDriver{ObjectMeta: meta.ObjectMeta{Name: modelstore.DriverName}},
	)
	all = append(all, objs...)
	return ctrlfake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithStatusSubresource(
			&workercore.ModelDeployment{},
			&workercore.ModelDeploymentForger{},
			&workercore.ModelDeploymentScaler{},
			&workercore.ModelArtifact{},
			&workercore.ModelKernelArtifact{},
			&workercore.ModelDeploymentForgerStateArtifact{},
			&workercore.ModelPrefetch{},
			&workercore.NodeModelStore{},
			&core.Pod{},
			&kueue.Workload{},
		).
		WithIndex(&core.Pod{}, "spec.nodeName", func(obj ctrlcli.Object) []string {
			pod, ok := obj.(*core.Pod)
			if !ok || pod.Spec.NodeName == "" {
				return nil
			}
			return []string{pod.Spec.NodeName}
		}).
		WithIndex(&core.Pod{}, kueuepod.PodGroupNameCacheKey, func(obj ctrlcli.Object) []string {
			pod, ok := obj.(*core.Pod)
			if !ok {
				return nil
			}
			group := pod.Labels[kueuepodconst.GroupNameLabel]
			if group == "" {
				return nil
			}
			return []string{group}
		}).
		WithIndex(&core.Pod{}, modelDeploymentDrainIndexPodUID, func(obj ctrlcli.Object) []string {
			return []string{string(obj.GetUID())}
		}).
		WithIndex(&workercore.ModelPrefetch{}, modelPrefetchArtifactIndex, modelPrefetchArtifactIndexValues).
		WithObjects(all...).
		WithInterceptorFuncs(interceptor.Funcs{
			Create: func(ctx context.Context, c ctrlcli.WithWatch, obj ctrlcli.Object, opts ...ctrlcli.CreateOption) error {
				n := seq.Add(1)
				if obj.GetName() == "" && obj.GetGenerateName() != "" {
					obj.SetName(fmt.Sprintf("%s%02d", obj.GetGenerateName(), n))
				}
				if obj.GetUID() == "" {
					obj.SetUID(types.UID(fmt.Sprintf("uid-%s-%d", obj.GetName(), n)))
				}
				if obj.GetGeneration() == 0 {
					obj.SetGeneration(1)
				}
				return c.Create(ctx, obj, opts...)
			},
			Update: func(ctx context.Context, c ctrlcli.WithWatch, obj ctrlcli.Object, opts ...ctrlcli.UpdateOption) error {
				if md, ok := obj.(*workercore.ModelDeployment); ok {
					var prev workercore.ModelDeployment
					if err := c.Get(ctx, ctrlcli.ObjectKeyFromObject(md), &prev); err == nil {
						if !kubemeta.DeepEqual(prev.Spec, md.Spec) && md.Generation == prev.Generation {
							md.Generation = prev.Generation + 1
						}
					}
				}
				return c.Update(ctx, obj, opts...)
			},
		}).
		Build()
}

func findForgerCondition(mdf *workercore.ModelDeploymentForger, condType string) *gpustack.Condition {
	for i := range mdf.Status.Conditions {
		if mdf.Status.Conditions[i].Type == condType {
			return &mdf.Status.Conditions[i]
		}
	}
	return nil
}

func findForgerRoleStatus(mdf *workercore.ModelDeploymentForger, roleName string) *workercore.ModelDeploymentForgerRoleStatus {
	for i := range mdf.Status.Roles {
		if mdf.Status.Roles[i].Name == roleName {
			return &mdf.Status.Roles[i]
		}
	}
	return nil
}

func markServingPodReadyEligible(t *testing.T, cli ctrlcli.Client, pod *core.Pod, nodeName, podIP string, port int) {
	t.Helper()
	var current core.Pod
	require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(pod), &current))
	current.Spec.NodeName = nodeName
	if current.Labels == nil {
		current.Labels = map[string]string{}
	}
	current.Labels[modelDeploymentLabelKeyEndpointEligible] = modelDeploymentEndpointEligibleValue
	if current.Annotations == nil {
		current.Annotations = map[string]string{}
	}
	current.Annotations["prometheus.io/scrape"] = "true"
	current.Annotations["prometheus.io/port"] = strconv.Itoa(port)
	current.Annotations["prometheus.io/path"] = "/metrics"
	current.Annotations["prometheus.io/scheme"] = "http"
	if len(current.Spec.Containers) > 0 {
		hasPort := false
		for _, p := range current.Spec.Containers[0].Ports {
			if int(p.ContainerPort) == port {
				hasPort = true
				break
			}
		}
		if !hasPort {
			current.Spec.Containers[0].Ports = append(current.Spec.Containers[0].Ports, core.ContainerPort{
				Name:          "http",
				ContainerPort: int32(port),
			})
		}
	}
	require.NoError(t, cli.Update(context.Background(), &current))

	require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(pod), &current))
	current.Status.Phase = core.PodRunning
	current.Status.PodIP = podIP
	current.Status.Conditions = []core.PodCondition{{Type: core.PodReady, Status: core.ConditionTrue}}
	current.Status.ContainerStatuses = []core.ContainerStatus{{Name: modelDeploymentMainContainerName, Ready: true}}
	require.NoError(t, cli.Status().Update(context.Background(), &current))
	*pod = current
}

type mockSentinelServer struct {
	Server *httptest.Server
	Host   string
	Port   int

	mu                     sync.Mutex
	BootID                 string
	Ready                  bool
	RunningReqs            float64
	WaitingReqs            float64
	ProbeState             string
	ProbeCompleteOnNextGet bool
	ProbePayload           *runtimecontrol.ProbePayload
	ProbeStartCalls        int
	ProbeGetCalls          int
	ProbeDeleteCalls       int

	DefaultDispatchDigest string
	DefaultLoadedKeys     []string
	DefaultLoadError      string
	PodRuntimeByKernel    map[string]runtimecontrol.RuntimeConfigState
}

func newMockSentinelServer(t *testing.T, key1 string) *mockSentinelServer {
	t.Helper()
	hidden := int64(4096)
	ms := &mockSentinelServer{
		BootID:      "boot-leader-1",
		Ready:       true,
		RunningReqs: 4,
		WaitingReqs: 0,
		ProbePayload: &runtimecontrol.ProbePayload{
			SchemaVersion: modelforger.FlashInferTraceSchemaVersion,
			Engine:        "vLLM",
			EngineVersion: "0.19.0",
			Manufacturer:  nodefeature.ManufacturerNVIDIA,
			Architecture:  "sm_90a",
			Definitions: []runtimecontrol.ProbeDefinition{
				{
					Name:           "rmsnorm_h4096",
					OpType:         modelkernelkey.OpFamilyRMSNorm,
					LocalKernelKey: key1,
					Axes: map[string]runtimecontrol.ProbeAxisSpec{
						"num_tokens":  {Type: "var"},
						"hidden_size": {Type: "const", Value: &hidden},
					},
					Inputs: map[string]runtimecontrol.ProbeTensorSpec{
						"x":      {Shape: []string{"num_tokens", "hidden_size"}, Dtype: "bfloat16"},
						"weight": {Shape: []string{"hidden_size"}, Dtype: "bfloat16"},
					},
					Outputs: map[string]runtimecontrol.ProbeTensorSpec{
						"out": {Shape: []string{"num_tokens", "hidden_size"}, Dtype: "bfloat16"},
					},
					Reference: "def run(x, weight): return x * weight",
				},
			},
			Workloads: []runtimecontrol.ProbeWorkload{
				{
					UUID:               "wl-1",
					Definition:         "rmsnorm_h4096",
					LocalKernelKey:     key1,
					Axes:               map[string]int64{"num_tokens": 128},
					Inputs:             map[string]runtimecontrol.ProbeWorkloadInput{"x": {Type: "random"}, "weight": {Type: "random"}},
					ObservedDurationUs: 42.5,
					CallCount:          16,
				},
			},
			Bottlenecks: []runtimecontrol.ProbeBottleneck{
				{
					LocalKernelKey:      key1,
					OpFamily:            modelkernelkey.OpFamilyRMSNorm,
					GPUTimeUs:           680.0,
					GPUTimeSharePercent: 18.5,
					CallCount:           16,
				},
				{
					LocalKernelKey:      "vllm/0.19/nvidia/sm_90a/gemm/0123456789abcdef",
					OpFamily:            "gemm",
					GPUTimeUs:           2400.0,
					GPUTimeSharePercent: 65.0,
					CallCount:           16,
				},
			},
			Diagnostics: runtimecontrol.ProbeDiagnostics{
				StepsCaptured:    4,
				WallClockSeconds: 0.35,
			},
		},
		PodRuntimeByKernel: map[string]runtimecontrol.RuntimeConfigState{},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ms.mu.Lock()
		defer ms.mu.Unlock()

		switch r.URL.Path {
		case "/v1/completions":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":      "cmpl-probe",
				"choices": []map[string]any{{"text": "ok"}},
			})
		case "/metrics":
			w.Header().Set("Content-Type", "text/plain; version=0.0.4")
			_, _ = fmt.Fprintf(w,
				"vllm:num_requests_running %.1f\nvllm:num_requests_waiting %.1f\n"+
					"vllm:prompt_tokens_total 1000\nvllm:generation_tokens_total 2000\n",
				ms.RunningReqs, ms.WaitingReqs,
			)
		case runtimecontrol.PathLive:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(runtimecontrol.LiveResponse{
				Alive:  true,
				BootID: ms.BootID,
				Paused: false,
			})
		case runtimecontrol.PathPause:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(runtimecontrol.PauseResponse{
				Paused: false,
				BootID: ms.BootID,
			})
		case runtimecontrol.PathAck:
			var ackReq runtimecontrol.AckRequest
			_ = json.NewDecoder(r.Body).Decode(&ackReq)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(runtimecontrol.ReadyResponse{
				Ready:                  ms.Ready,
				BootID:                 ms.BootID,
				ObservedGeneration:     ptr.To(ackReq.ObservedGeneration),
				AppliedConfigDigest:    ackReq.AppliedConfigDigest,
				LoadedKernelKeys:       slices.Clone(ms.DefaultLoadedKeys),
				DispatchManifestDigest: ms.DefaultDispatchDigest,
				KernelLoadError:        ms.DefaultLoadError,
			})
		case runtimecontrol.PathReady:
			w.Header().Set("Content-Type", "application/json")
			if !ms.Ready {
				w.WriteHeader(http.StatusServiceUnavailable)
			}
			_ = json.NewEncoder(w).Encode(runtimecontrol.ReadyResponse{
				Ready:                  ms.Ready,
				BootID:                 ms.BootID,
				LoadedKernelKeys:       slices.Clone(ms.DefaultLoadedKeys),
				DispatchManifestDigest: ms.DefaultDispatchDigest,
				KernelLoadError:        ms.DefaultLoadError,
			})
		case runtimecontrol.PathRuntimeConfig:
			artifactKey := r.URL.Query().Get("artifact")
			if st, ok := ms.PodRuntimeByKernel[artifactKey]; ok {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(st)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(runtimecontrol.RuntimeConfigState{
				Engine:                 "vllm",
				BootID:                 ms.BootID,
				Ready:                  ms.Ready,
				Paused:                 false,
				LoadedKernelKeys:       slices.Clone(ms.DefaultLoadedKeys),
				DispatchManifestDigest: ms.DefaultDispatchDigest,
				KernelLoadError:        ms.DefaultLoadError,
			})
		case runtimecontrol.PathProbe:
			switch r.Method {
			case http.MethodPost:
				ms.ProbeStartCalls++
				var reqBody runtimecontrol.ProbeRequest
				_ = json.NewDecoder(r.Body).Decode(&reqBody)
				if reqBody.ExpectedBootID != ms.BootID {
					w.WriteHeader(http.StatusConflict)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"error":            "boot_id_mismatch",
						"boot_id":          ms.BootID,
						"expected_boot_id": reqBody.ExpectedBootID,
					})
					return
				}
				ms.ProbeState = runtimecontrol.ProbeStateRunning
				ms.ProbeCompleteOnNextGet = true
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusAccepted)
				_ = json.NewEncoder(w).Encode(runtimecontrol.ProbeResponse{
					BootID:  ms.BootID,
					State:   runtimecontrol.ProbeStateRunning,
					ProbeID: fmt.Sprintf("probe-%d", ms.ProbeStartCalls),
					Steps:   reqBody.Steps,
				})
			case http.MethodGet:
				ms.ProbeGetCalls++
				if ms.ProbeCompleteOnNextGet {
					ms.ProbeState = runtimecontrol.ProbeStateCompleted
					ms.ProbeCompleteOnNextGet = false
				}
				if ms.ProbeState == "" {
					ms.ProbeState = runtimecontrol.ProbeStateIdle
				}
				resp := runtimecontrol.ProbeResponse{
					BootID: ms.BootID,
					State:  ms.ProbeState,
				}
				if ms.ProbeState == runtimecontrol.ProbeStateCompleted && ms.ProbePayload != nil {
					cp := *ms.ProbePayload
					resp.Payload = &cp
					resp.Diagnostics = cp.Diagnostics
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(resp)
			case http.MethodDelete:
				ms.ProbeDeleteCalls++
				ms.ProbeState = runtimecontrol.ProbeStateAborted
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(runtimecontrol.ProbeResponse{
					BootID: ms.BootID,
					State:  runtimecontrol.ProbeStateAborted,
				})
			default:
				w.WriteHeader(http.StatusMethodNotAllowed)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	host, portStr, err := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
	require.NoError(t, err)
	port, err := strconv.Atoi(portStr)
	require.NoError(t, err)
	ms.Server = srv
	ms.Host = host
	ms.Port = port
	return ms
}

func (ms *mockSentinelServer) SetProbeSingleKey(key, opFamily, defName string) {
	ms.mu.Lock()
	defer ms.mu.Unlock()
	hidden := int64(4096)
	ms.ProbePayload = &runtimecontrol.ProbePayload{
		SchemaVersion: modelforger.FlashInferTraceSchemaVersion,
		Engine:        "vLLM",
		EngineVersion: "0.19.0",
		Manufacturer:  nodefeature.ManufacturerNVIDIA,
		Architecture:  "sm_90a",
		Definitions: []runtimecontrol.ProbeDefinition{
			{
				Name:           defName,
				OpType:         opFamily,
				LocalKernelKey: key,
				Axes: map[string]runtimecontrol.ProbeAxisSpec{
					"num_tokens":  {Type: "var"},
					"hidden_size": {Type: "const", Value: &hidden},
				},
				Inputs: map[string]runtimecontrol.ProbeTensorSpec{
					"x":      {Shape: []string{"num_tokens", "hidden_size"}, Dtype: "bfloat16"},
					"weight": {Shape: []string{"hidden_size"}, Dtype: "bfloat16"},
				},
				Outputs: map[string]runtimecontrol.ProbeTensorSpec{
					"out": {Shape: []string{"num_tokens", "hidden_size"}, Dtype: "bfloat16"},
				},
				Reference: "def run(x, weight): return x * weight",
			},
		},
		Workloads: []runtimecontrol.ProbeWorkload{
			{
				UUID:               "wl-" + defName,
				Definition:         defName,
				LocalKernelKey:     key,
				Axes:               map[string]int64{"num_tokens": 256},
				Inputs:             map[string]runtimecontrol.ProbeWorkloadInput{"x": {Type: "random"}, "weight": {Type: "random"}},
				ObservedDurationUs: 55.0,
				CallCount:          12,
			},
		},
		Bottlenecks: []runtimecontrol.ProbeBottleneck{
			{
				LocalKernelKey:      key,
				OpFamily:            opFamily,
				GPUTimeUs:           660.0,
				GPUTimeSharePercent: 22.0,
				CallCount:           12,
			},
		},
		Diagnostics: runtimecontrol.ProbeDiagnostics{
			StepsCaptured:    4,
			WallClockSeconds: 0.25,
		},
	}
}

func TestModelDeploymentForger_BindingAndModeLifecycle(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)

	t.Run("TargetNotFound sets Bound False and Ready Degraded", func(t *testing.T) {
		mdf := newTestModelDeploymentForger()
		cli := newForgerTestFakeClient(mdf)
		r := &ModelDeploymentForgerReconciler{
			Client:    cli,
			APIReader: cli,
			Recorder:  ctrlrecord.NewFakeRecorder(32),
			Now:       func() time.Time { return now },
		}
		req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}

		// Pass 1 adds finalizer; Pass 2 observes missing target.
		_, err := r.Reconcile(context.Background(), req)
		require.NoError(t, err)
		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)

		var got workercore.ModelDeploymentForger
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
		assert.Contains(t, got.Finalizers, workercore.ModelDeploymentForgerFinalizerKey)
		bound := findForgerCondition(&got, workercore.ModelDeploymentForgerConditionTypeBound)
		require.NotNil(t, bound)
		assert.Equal(t, meta.ConditionFalse, bound.Status)
		assert.Equal(t, workercore.ModelDeploymentForgerReasonTargetNotFound, bound.Reason)
	})

	t.Run("InvalidBinding and AlreadyBound across modes", func(t *testing.T) {
		mdInvalid := newForgerTestDeployment(func(md *workercore.ModelDeployment) {
			md.Annotations = map[string]string{
				workercore.ModelDeploymentForgerBindingAnnotationKey: "{corrupt-json",
			}
		})
		mdf := newTestModelDeploymentForger()
		cli := newForgerTestFakeClient(mdInvalid, mdf)
		rec := ctrlrecord.NewFakeRecorder(32)
		r := &ModelDeploymentForgerReconciler{Client: cli, APIReader: cli, Recorder: rec, Now: func() time.Time { return now }}
		req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}

		_, err := r.Reconcile(context.Background(), req)
		require.NoError(t, err)
		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)

		var got workercore.ModelDeploymentForger
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
		bound := findForgerCondition(&got, workercore.ModelDeploymentForgerConditionTypeBound)
		require.NotNil(t, bound)
		assert.Equal(t, meta.ConditionFalse, bound.Status)
		assert.Equal(t, workercore.ModelDeploymentForgerReasonInvalidBinding, bound.Reason)

		// Replace annotation with another owner's valid binding.
		var liveMD workercore.ModelDeployment
		require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(mdInvalid), &liveMD))
		otherRaw, err := json.Marshal(workercore.ModelDeploymentForgerBinding{
			ForgerName: "other-forger",
			ForgerUID:  "other-uid",
			Term:       3,
		})
		require.NoError(t, err)
		liveMD.Annotations[workercore.ModelDeploymentForgerBindingAnnotationKey] = string(otherRaw)
		require.NoError(t, cli.Update(context.Background(), &liveMD))

		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
		bound = findForgerCondition(&got, workercore.ModelDeploymentForgerConditionTypeBound)
		require.NotNil(t, bound)
		assert.Equal(t, workercore.ModelDeploymentForgerReasonAlreadyBound, bound.Reason)
	})

	t.Run("TargetReplaced blocks until spec generation increments", func(t *testing.T) {
		md := newForgerTestDeployment(func(md *workercore.ModelDeployment) {
			md.UID = "md-new-uid"
		})
		mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
			f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
			f.Generation = 2
			f.Status.ObservedGeneration = 2
			f.Status.Binding = &workercore.ModelDeploymentForgerBindingStatus{
				TargetUID:  "md-old-uid",
				TargetName: "qwen-pd",
				Term:       1,
			}
		})
		cli := newForgerTestFakeClient(md, mdf)
		r := &ModelDeploymentForgerReconciler{
			Client:        cli,
			APIReader:     cli,
			Recorder:      ctrlrecord.NewFakeRecorder(32),
			Now:           func() time.Time { return now },
			OperatorImage: "gpustack/gpustack-operator:test",
		}
		req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}

		_, err := r.Reconcile(context.Background(), req)
		require.NoError(t, err)

		var got workercore.ModelDeploymentForger
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
		bound := findForgerCondition(&got, workercore.ModelDeploymentForgerConditionTypeBound)
		require.NotNil(t, bound)
		assert.Equal(t, meta.ConditionFalse, bound.Status)
		assert.Equal(t, workercore.ModelDeploymentForgerReasonTargetReplaced, bound.Reason)

		// Bump Generation to acknowledge target replacement -> binds at Term 2.
		got.Generation = 3
		require.NoError(t, cli.Update(context.Background(), &got))
		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)

		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
		bound = findForgerCondition(&got, workercore.ModelDeploymentForgerConditionTypeBound)
		require.NotNil(t, bound)
		assert.Equal(t, meta.ConditionTrue, bound.Status)
		require.NotNil(t, got.Status.Binding)
		assert.Equal(t, "md-new-uid", got.Status.Binding.TargetUID)
	})

	t.Run("Suspend ModeSwitch and Deletion preserve scaler-binding and clean up active sandbox", func(t *testing.T) {
		scalerBindingRaw := `{"scalerName":"qwen-scaler","scalerUID":"scaler-uid-1","term":5}`
		scalerDecisionRaw := `{"scalerUID":"scaler-uid-1","decisionID":"d-5","term":5,"vector":{"decode":2}}`
		md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
			d.Annotations = map[string]string{
				workercore.ModelDeploymentScalerBindingAnnotationKey:  scalerBindingRaw,
				workercore.ModelDeploymentScalerDecisionAnnotationKey: scalerDecisionRaw,
			}
		})
		mdf := newTestModelDeploymentForger()
		sandboxCM := &core.ConfigMap{
			ObjectMeta: meta.ObjectMeta{
				Namespace: mdf.Namespace,
				Name:      "qwen-decode-forger-decode-gen-1-input",
				Labels: map[string]string{
					modelforger.SandboxLabelName:     "model-deployment-forger",
					modelforger.SandboxLabelInstance: mdf.Name,
				},
			},
		}
		sandboxPod := &core.Pod{
			ObjectMeta: meta.ObjectMeta{
				Namespace: mdf.Namespace,
				Name:      "qwen-decode-forger-decode-gen-1-sandbox",
				UID:       "sb-pod-uid-1",
				Labels: map[string]string{
					modelforger.SandboxLabelName:     "model-deployment-forger",
					modelforger.SandboxLabelInstance: mdf.Name,
				},
			},
		}

		cli := newForgerTestFakeClient(md, mdf, sandboxCM, sandboxPod)
		r := &ModelDeploymentForgerReconciler{
			Client:        cli,
			APIReader:     cli,
			Recorder:      ctrlrecord.NewFakeRecorder(32),
			Now:           func() time.Time { return now },
			OperatorImage: "gpustack/gpustack-operator:test",
		}
		req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}

		// Acquire Active binding at Term 1.
		_, err := r.Reconcile(context.Background(), req)
		require.NoError(t, err)
		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)

		var liveMD workercore.ModelDeployment
		require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(md), &liveMD))
		assert.Equal(t, scalerBindingRaw, liveMD.Annotations[workercore.ModelDeploymentScalerBindingAnnotationKey])
		binding, hasBinding, err := readForgerBinding(&liveMD)
		require.NoError(t, err)
		require.True(t, hasBinding)
		assert.Equal(t, int64(1), binding.Term)

		// Attach activeSandbox status, then Suspend: true -> releases forger-binding and cleans up sandbox Pod + CM.
		var liveMDF workercore.ModelDeploymentForger
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &liveMDF))
		liveMDF.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
			Name:  "decode",
			Phase: workercore.ModelDeploymentForgerRolePhaseForging,
			ActiveSandbox: &workercore.ModelDeploymentForgerSandboxStatus{
				PodName:       sandboxPod.Name,
				PodUID:        string(sandboxPod.UID),
				ConfigMapName: sandboxCM.Name,
			},
		}}
		require.NoError(t, cli.Status().Update(context.Background(), &liveMDF))

		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &liveMDF))
		liveMDF.Spec.Suspend = true
		liveMDF.Generation++
		require.NoError(t, cli.Update(context.Background(), &liveMDF))

		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)

		require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(md), &liveMD))
		assert.Empty(t, liveMD.Annotations[workercore.ModelDeploymentForgerBindingAnnotationKey])
		assert.Equal(t, scalerBindingRaw, liveMD.Annotations[workercore.ModelDeploymentScalerBindingAnnotationKey],
			"scaler-binding must stay completely untouched")
		assert.Equal(t, scalerDecisionRaw, liveMD.Annotations[workercore.ModelDeploymentScalerDecisionAnnotationKey],
			"scaler-decision must stay completely untouched")
		assert.True(t, kerrors.IsNotFound(cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(sandboxPod), &core.Pod{})))
		assert.True(t, kerrors.IsNotFound(cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(sandboxCM), &core.ConfigMap{})))

		// Unsuspend back to Active -> re-acquires at monotonic Term 2!
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &liveMDF))
		liveMDF.Spec.Suspend = false
		liveMDF.Generation++
		require.NoError(t, cli.Update(context.Background(), &liveMDF))
		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)

		require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(md), &liveMD))
		binding, hasBinding, err = readForgerBinding(&liveMD)
		require.NoError(t, err)
		require.True(t, hasBinding)
		assert.Equal(t, int64(2), binding.Term)

		// Switch to ObserveOnly -> releases forger-binding while keeping Bound=True and Active=False/ObserveOnlyMode.
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &liveMDF))
		liveMDF.Spec.Mode = workercore.ModelDeploymentForgerModeObserveOnly
		liveMDF.Generation++
		require.NoError(t, cli.Update(context.Background(), &liveMDF))
		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)

		require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(md), &liveMD))
		assert.Empty(t, liveMD.Annotations[workercore.ModelDeploymentForgerBindingAnnotationKey])
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &liveMDF))
		assert.Equal(t, workercore.ModelDeploymentForgerReasonObserveOnlyMode,
			findForgerCondition(&liveMDF, workercore.ModelDeploymentForgerConditionTypeActive).Reason)

		// Re-enter Active -> Term 3, then Delete -> releases binding, decision, and finalizer cleanly.
		liveMDF.Spec.Mode = workercore.ModelDeploymentForgerModeActive
		liveMDF.Generation++
		require.NoError(t, cli.Update(context.Background(), &liveMDF))
		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)

		require.NoError(t, cli.Delete(context.Background(), &liveMDF))
		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)

		assert.True(t, kerrors.IsNotFound(cli.Get(context.Background(), req.NamespacedName, &workercore.ModelDeploymentForger{})))
		require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(md), &liveMD))
		assert.Empty(t, liveMD.Annotations[workercore.ModelDeploymentForgerBindingAnnotationKey])
		assert.Equal(t, scalerBindingRaw, liveMD.Annotations[workercore.ModelDeploymentScalerBindingAnnotationKey])
	})
}

func TestModelDeploymentForger_RuntimeHoldsAndBlockedConditions(t *testing.T) {
	now := time.Date(2026, 11, 27, 12, 30, 0, 0, time.UTC)

	cases := []struct {
		name       string
		mutateMD   func(*workercore.ModelDeployment)
		mutateMDF  func(*workercore.ModelDeploymentForger)
		extraObjs  func() []ctrlcli.Object
		wantReason string
	}{
		{
			name: "RolePaused when spec.roles[].pause is true",
			mutateMD: func(md *workercore.ModelDeployment) {
				md.Spec.Roles[0].Pause = true
			},
			wantReason: workercore.ModelDeploymentForgerReasonRolePaused,
		},
		{
			name: "RuntimeControlUnsynced when status.roles[].runtimeControl.synced is false",
			mutateMD: func(md *workercore.ModelDeployment) {
				md.Status.Roles = []workercore.ModelDeploymentRoleStatus{{
					Name: "decode",
					Kind: workercore.ModelDeploymentRoleKindServer,
					RuntimeControl: &workercore.ModelDeploymentRoleRuntimeControlStatus{
						ObservedGeneration: 1,
						Synced:             false,
						Reason:             ModelDeploymentReasonRuntimeControlReconciling,
					},
				}}
			},
			wantReason: workercore.ModelDeploymentForgerReasonRuntimeControlUnsynced,
		},
		{
			name: "RetirementInProgress when md.Status.Retirement is active",
			mutateMD: func(md *workercore.ModelDeployment) {
				md.Status.Retirement = &workercore.ModelDeploymentRetirementStatus{
					RoleName:       "decode",
					ReplicaOrdinal: 1,
					State:          workercore.ModelDeploymentRetirementStateDraining,
				}
			},
			wantReason: workercore.ModelDeploymentForgerReasonRetirementInProgress,
		},
		{
			name: "PeerSyncDisabled when ModelDeployment reports KernelsReady False PeerSyncDisabled",
			mutateMD: func(md *workercore.ModelDeployment) {
				ModelDeploymentConditionKernelsReady.False(
					md, workercore.ModelDeploymentReasonKernelPeerSyncDisabled, "peer sync is disabled on node-1",
				)
			},
			wantReason: workercore.ModelDeploymentForgerReasonPeerSyncDisabled,
		},
		{
			name: "SandboxQuotaPending when ForgeSandbox stays unscheduled past 60s grace window",
			mutateMDF: func(mdf *workercore.ModelDeploymentForger) {
				started := meta.NewTime(now.Add(-90 * time.Second))
				mdf.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
					Name:             "decode",
					Phase:            workercore.ModelDeploymentForgerRolePhaseForging,
					ActiveGeneration: 1,
					ActiveSandbox: &workercore.ModelDeploymentForgerSandboxStatus{
						PodName:   "qwen-decode-forger-decode-gen-1-sandbox",
						PodUID:    "sb-quota-uid",
						StartedAt: &started,
					},
				}}
			},
			extraObjs: func() []ctrlcli.Object {
				return []ctrlcli.Object{
					&core.Pod{
						ObjectMeta: meta.ObjectMeta{
							Namespace: "team-a",
							Name:      "qwen-decode-forger-decode-gen-1-sandbox",
							UID:       "sb-quota-uid",
						},
						Status: core.PodStatus{Phase: core.PodPending},
					},
				}
			},
			wantReason: workercore.ModelDeploymentForgerReasonSandboxQuotaPending,
		},
		{
			name: "PinnedCapacityExceeded when ModelKernelArtifact reports PinnedCapacityExceeded",
			mutateMDF: func(mdf *workercore.ModelDeploymentForger) {
				mdf.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
					Name:                 "decode",
					Phase:                workercore.ModelDeploymentForgerRolePhaseIdle,
					ActiveGeneration:     1,
					ActiveKernelArtifact: "qwen-decode-forger-decode-gen-1",
				}}
			},
			extraObjs: func() []ctrlcli.Object {
				mka := newNodeStoreKernelArtifact("qwen-decode-forger-decode-gen-1", "team-a", "1", "a", func(k *workercore.ModelKernelArtifact) {
					k.Spec.Source.NodeStore.ForgerRef = workercore.ModelKernelArtifactForgerReference{
						Name: "qwen-decode-forger",
						UID:  "mdf-uid-1",
					}
					ModelKernelArtifactConditionPinned.False(
						k, workercore.ModelKernelArtifactReasonPinnedCapacityExceeded, "pin cap reached",
					)
				})
				return []ctrlcli.Object{mka}
			},
			wantReason: workercore.ModelDeploymentForgerReasonPinnedCapacityExceeded,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			md := newForgerTestDeployment()
			if tc.mutateMD != nil {
				tc.mutateMD(md)
			}
			mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
				f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
			})
			if tc.mutateMDF != nil {
				tc.mutateMDF(mdf)
			}
			objs := []ctrlcli.Object{md, mdf}
			if tc.extraObjs != nil {
				objs = append(objs, tc.extraObjs()...)
			}
			cli := newForgerTestFakeClient(objs...)
			r := &ModelDeploymentForgerReconciler{
				Client:        cli,
				APIReader:     cli,
				Recorder:      ctrlrecord.NewFakeRecorder(32),
				Now:           func() time.Time { return now },
				OperatorImage: "gpustack/gpustack-operator:test",
			}
			req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}
			_, err := r.Reconcile(context.Background(), req)
			require.NoError(t, err)

			var got workercore.ModelDeploymentForger
			require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
			blocked := findForgerCondition(&got, workercore.ModelDeploymentForgerConditionTypeBlocked)
			require.NotNil(t, blocked)
			assert.Equal(t, meta.ConditionTrue, blocked.Status)
			assert.Equal(t, tc.wantReason, blocked.Reason)
		})
	}
}

func TestModelDeploymentForger_ObserveOnlyShadowAndSkipModes(t *testing.T) {
	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	sentinel := newMockSentinelServer(t, key1)
	now := time.Date(2026, 11, 27, 13, 0, 0, 0, time.UTC)
	curNow := now

	t.Run("ObserveOnly gates on minActiveRequests distills non-GEMM bottlenecks and never creates sandbox", func(t *testing.T) {
		node0 := newForgerTestNode("node-0")
		md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
			d.Spec.Roles[0].Replicas = 1
		})
		mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
			f.Spec.Mode = workercore.ModelDeploymentForgerModeObserveOnly
			f.Spec.Probe.MinActiveRequests = ptr.To[int32](2)
		})
		cli := newForgerTestFakeClient(node0, md, mdf)

		mdRec := &ModelDeploymentReconciler{Client: cli, APIReader: cli}
		_, err := mdRec.Reconcile(context.Background(), ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(md)})
		require.NoError(t, err)
		var pods core.PodList
		require.NoError(t, cli.List(context.Background(), &pods, ctrlcli.InNamespace(md.Namespace)))
		require.Len(t, pods.Items, 1)
		leader := pods.Items[0].DeepCopy()
		markServingPodReadyEligible(t, cli, leader, "node-0", sentinel.Host, sentinel.Port)

		r := &ModelDeploymentForgerReconciler{
			Client:        cli,
			APIReader:     cli,
			Recorder:      ctrlrecord.NewFakeRecorder(32),
			Now:           func() time.Time { return curNow },
			OperatorImage: "gpustack/gpustack-operator:test",
		}
		req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}

		// Finalizer pass.
		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)

		// Running requests (1) < MinActiveRequests (2) -> stays Idle without probing!
		sentinel.mu.Lock()
		sentinel.RunningReqs = 1
		beforeStarts := sentinel.ProbeStartCalls
		sentinel.mu.Unlock()

		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)
		sentinel.mu.Lock()
		assert.Equal(t, beforeStarts, sentinel.ProbeStartCalls, "must wait for minActiveRequests before arming probe")
		sentinel.RunningReqs = 4
		sentinel.mu.Unlock()

		// Traffic >= 2 -> Pass 1 arms probe (Probing), Pass 2 collects distilled bottlenecks and returns to Idle.
		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)
		var mid workercore.ModelDeploymentForger
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &mid))
		rs := findForgerRoleStatus(&mid, "decode")
		require.NotNil(t, rs)
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseProbing, rs.Phase)

		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &mid))
		rs = findForgerRoleStatus(&mid, "decode")
		require.NotNil(t, rs)
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
		require.Len(t, rs.ObservedBottlenecks, 1, "dense GEMM bottleneck must be filtered out")
		assert.Equal(t, key1, rs.ObservedBottlenecks[0].LocalKernelKey)
		assert.Equal(t, modelkernelkey.OpFamilyRMSNorm, rs.ObservedBottlenecks[0].OpFamily)

		// Verify zero ForgeSandbox Pods or ConfigMaps were created and ModelDeployment was not mutated.
		var allPods core.PodList
		require.NoError(t, cli.List(context.Background(), &allPods, ctrlcli.InNamespace(md.Namespace)))
		assert.Len(t, allPods.Items, 1, "ObserveOnly must never create ForgeSandbox Pods")
		var liveMD workercore.ModelDeployment
		require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(md), &liveMD))
		assert.Nil(t, liveMD.Spec.Roles[0].KernelArtifactRef)

		// Cooldown check: reconciling again before 600s does not arm a second probe.
		curNow = curNow.Add(60 * time.Second)
		sentinel.mu.Lock()
		startsAfterFirst := sentinel.ProbeStartCalls
		sentinel.mu.Unlock()
		res, err := r.Reconcile(context.Background(), req)
		require.NoError(t, err)
		assert.Greater(t, res.RequeueAfter, 500*time.Second)
		sentinel.mu.Lock()
		assert.Equal(t, startsAfterFirst, sentinel.ProbeStartCalls, "cooldownSeconds must hold subsequent probes")
		sentinel.mu.Unlock()
	})

	t.Run("Shadow publishes verified ModelKernelArtifact without mutating ModelDeployment and skips covered keys next pass", func(t *testing.T) {
		curNow = now
		tokenFile := filepath.Join(t.TempDir(), "ingest-token")
		require.NoError(t, os.WriteFile(tokenFile, []byte("projected-ingest-jwt"), 0o600))

		node0 := newForgerTestNode("node-0")
		nms0 := &workercore.NodeModelStore{
			ObjectMeta: meta.ObjectMeta{Name: "node-0"},
			Spec:       workercore.NodeModelStoreSpec{PeerSyncEnabled: ptr.To(true)},
		}
		md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
			d.Spec.Roles[0].Replicas = 1
		})
		mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
			f.Spec.Mode = workercore.ModelDeploymentForgerModeShadow
		})
		cli := newForgerTestFakeClient(node0, nms0, md, mdf)

		mdRec := &ModelDeploymentReconciler{Client: cli, APIReader: cli}
		_, err := mdRec.Reconcile(context.Background(), ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(md)})
		require.NoError(t, err)
		var pods core.PodList
		require.NoError(t, cli.List(context.Background(), &pods, ctrlcli.InNamespace(md.Namespace)))
		require.Len(t, pods.Items, 1)
		leader := pods.Items[0].DeepCopy()
		markServingPodReadyEligible(t, cli, leader, "node-0", sentinel.Host, sentinel.Port)

		manifestDigest := "sha256:" + strings.Repeat("b", 64)
		dispatchDigest := "sha256:" + strings.Repeat("c", 64)

		mmTLS := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(t, "Bearer projected-ingest-jwt", r.Header.Get("Authorization"))
			var ireq modelstore.IngestTreeRequest
			require.NoError(t, json.NewDecoder(r.Body).Decode(&ireq))

			// Verify activeSandbox.podUID was persisted in ModelDeploymentForger.status BEFORE ingest!
			var checkMDF workercore.ModelDeploymentForger
			require.NoError(t, cli.Get(context.Background(), types.NamespacedName{Namespace: ireq.Namespace, Name: ireq.ForgerName}, &checkMDF))
			rs := findForgerRoleStatus(&checkMDF, "decode")
			require.NotNil(t, rs)
			require.NotNil(t, rs.ActiveSandbox, "activeSandbox must be persisted before calling /ingest/v1/trees")
			assert.Equal(t, ireq.PodUID, rs.ActiveSandbox.PodUID)

			var storeObj workercore.NodeModelStore
			require.NoError(t, cli.Get(context.Background(), types.NamespacedName{Name: "node-0"}, &storeObj))
			storeObj.Status.Models = append(storeObj.Status.Models, workercore.NodeModelStoreModel{
				Digest:    manifestDigest,
				State:     workercore.NodeModelStoreModelStateReady,
				SizeBytes: 8192,
				Source:    workercore.NodeModelStoreModelSourceForge,
			})
			require.NoError(t, cli.Status().Update(context.Background(), &storeObj))

			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(modelstore.IngestTreeResponse{
				ManifestDigest:         manifestDigest,
				DispatchManifestDigest: dispatchDigest,
				SizeBytes:              8192,
				FileCount:              4,
				SeedNode:               "node-0",
			})
		}))
		defer mmTLS.Close()
		mmHost, mmPortStr, err := net.SplitHostPort(strings.TrimPrefix(mmTLS.URL, "https://"))
		require.NoError(t, err)
		mmPort, err := strconv.Atoi(mmPortStr)
		require.NoError(t, err)

		ingestCli, err := modelforger.NewIngestClient(
			modelforger.WithIngestTokenFile(tokenFile),
			modelforger.WithIngestInsecureSkipVerify(true),
		)
		require.NoError(t, err)

		mkaRec := &ModelKernelArtifactReconciler{Client: cli, Recorder: ctrlrecord.NewFakeRecorder(32), Now: func() time.Time { return curNow }}
		r := &ModelDeploymentForgerReconciler{
			Client:        cli,
			APIReader:     cli,
			Recorder:      ctrlrecord.NewFakeRecorder(32),
			Now:           func() time.Time { return curNow },
			IngestClient:  ingestCli,
			OperatorImage: "gpustack/gpustack-operator:test",
			ResolveSeedEndpoint: func(context.Context, string) (string, int, error) {
				return mmHost, mmPort, nil
			},
		}
		req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}

		// Finalizer -> Probing -> Forging.
		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)
		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)
		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)

		var mid workercore.ModelDeploymentForger
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &mid))
		rs := findForgerRoleStatus(&mid, "decode")
		require.NotNil(t, rs)
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseForging, rs.Phase)
		require.NotNil(t, rs.ActiveSandbox)
		sbPodKey := types.NamespacedName{Namespace: md.Namespace, Name: rs.ActiveSandbox.PodName}
		sbCMKey := types.NamespacedName{Namespace: md.Namespace, Name: rs.ActiveSandbox.ConfigMapName}

		// Runner exits 0, verifier running -> Verifying.
		var sbPod core.Pod
		require.NoError(t, cli.Get(context.Background(), sbPodKey, &sbPod))
		sbPod.Spec.NodeName = "node-0"
		require.NoError(t, cli.Update(context.Background(), &sbPod))
		require.NoError(t, cli.Get(context.Background(), sbPodKey, &sbPod))
		sbPod.Status.Phase = core.PodPending
		sbPod.Status.InitContainerStatuses = []core.ContainerStatus{
			{Name: modelforger.RunnerContainerName, State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 0}}},
			{Name: modelforger.VerifierContainerName, State: core.ContainerState{Running: &core.ContainerStateRunning{}}},
		}
		require.NoError(t, cli.Status().Update(context.Background(), &sbPod))

		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &mid))
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseVerifying, findForgerRoleStatus(&mid, "decode").Phase)

		// Verifier exits 0 -> Publishing + Ingest + ModelKernelArtifact created + Sandbox Pod/CM deleted.
		require.NoError(t, cli.Get(context.Background(), sbPodKey, &sbPod))
		sbPod.Status.Phase = core.PodRunning
		sbPod.Status.InitContainerStatuses[1].State = core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 0}}
		require.NoError(t, cli.Status().Update(context.Background(), &sbPod))

		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)

		mkaKey := types.NamespacedName{Namespace: md.Namespace, Name: "qwen-decode-forger-decode-gen-1"}
		var createdMKA workercore.ModelKernelArtifact
		require.NoError(t, cli.Get(context.Background(), mkaKey, &createdMKA))
		assert.True(t, kerrors.IsNotFound(cli.Get(context.Background(), sbPodKey, &core.Pod{})), "sandbox Pod must be deleted after ingest")
		assert.True(t, kerrors.IsNotFound(cli.Get(context.Background(), sbCMKey, &core.ConfigMap{})), "input ConfigMap must be deleted after ingest")

		// Reconcile ModelPrefetch + ModelKernelArtifact -> Resolved=True, nodes.ready=1, Pinned=True -> Shadow pass completes without touching ModelDeployment!
		pfRec := &ModelPrefetchReconciler{Client: cli, Recorder: ctrlrecord.NewFakeRecorder(32), Now: func() time.Time { return curNow }}
		_, err = pfRec.Reconcile(context.Background(), ctrlreconcile.Request{NamespacedName: ctrlcli.ObjectKey{Name: nodeModelStorePinnedRequestName}})
		require.NoError(t, err)
		_, err = mkaRec.Reconcile(context.Background(), ctrl.Request{NamespacedName: mkaKey})
		require.NoError(t, err)
		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)

		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &mid))
		rs = findForgerRoleStatus(&mid, "decode")
		require.NotNil(t, rs)
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
		assert.Equal(t, mkaKey.Name, rs.ActiveKernelArtifact)
		require.Len(t, rs.Generations, 1)
		assert.Equal(t, workercore.ModelDeploymentForgerGenerationOutcomePromoted, rs.Generations[0].Outcome)

		var liveMD workercore.ModelDeployment
		require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(md), &liveMD))
		assert.Nil(t, liveMD.Spec.Roles[0].KernelArtifactRef, "Shadow mode must NEVER mutate ModelDeployment")

		// Advance past cooldown with identical bottleneck -> skipped as NoEligibleBottlenecks!
		curNow = curNow.Add(700 * time.Second)
		skippedBefore := testutil.ToFloat64(ForgerPromotionsTotal.WithLabelValues(forgerPromotionOutcomeSkipped))
		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)
		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)

		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &mid))
		rs = findForgerRoleStatus(&mid, "decode")
		require.Len(t, rs.Generations, 1, "roles[].generations retains only the single latest generation")
		assert.Equal(t, int64(2), rs.ActiveGeneration)
		assert.Equal(t, int64(2), rs.Generations[0].Generation)
		assert.Equal(t, workercore.ModelDeploymentForgerGenerationOutcomeSkipped, rs.Generations[0].Outcome)
		assert.Equal(t, workercore.ModelDeploymentForgerReasonNoEligibleBottlenecks, rs.Generations[0].Reason)
		assert.Equal(t, skippedBefore+1, testutil.ToFloat64(ForgerPromotionsTotal.WithLabelValues(forgerPromotionOutcomeSkipped)))
	})
}

func TestModelDeploymentForger_SandboxAndPublishFailures(t *testing.T) {
	now := time.Date(2026, 11, 27, 14, 0, 0, 0, time.UTC)

	cases := []struct {
		name       string
		mutatePod  func(*core.Pod)
		ingestCode int
		sourceLost bool
		wantReason string
	}{
		{
			name: "forge-runner non-zero exit records RunnerFailed and deletes sandbox",
			mutatePod: func(p *core.Pod) {
				p.Spec.NodeName = "node-0"
				p.Status.Phase = core.PodFailed
				p.Status.InitContainerStatuses = []core.ContainerStatus{{
					Name:  modelforger.RunnerContainerName,
					State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 7, Message: "synth crash"}},
				}}
			},
			wantReason: "RunnerFailed",
		},
		{
			name: "forge-verifier non-zero exit records VerificationFailed and deletes sandbox",
			mutatePod: func(p *core.Pod) {
				p.Spec.NodeName = "node-0"
				p.Status.Phase = core.PodFailed
				p.Status.InitContainerStatuses = []core.ContainerStatus{
					{Name: modelforger.RunnerContainerName, State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 0}}},
					{Name: modelforger.VerifierContainerName, State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 2, Message: "atol exceeded"}}},
				}
			},
			wantReason: "VerificationFailed",
		},
		{
			name: "ingest 422 invalid output records IngestRejected and deletes sandbox",
			mutatePod: func(p *core.Pod) {
				p.Spec.NodeName = "node-0"
				p.Status.Phase = core.PodRunning
				p.Status.InitContainerStatuses = []core.ContainerStatus{
					{Name: modelforger.RunnerContainerName, State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 0}}},
					{Name: modelforger.VerifierContainerName, State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 0}}},
				}
			},
			ingestCode: http.StatusUnprocessableEntity,
			wantReason: "IngestRejected",
		},
		{
			name:       "ModelKernelArtifact SourceLost during Publishing fails cleanly for re-forging",
			sourceLost: true,
			wantReason: workercore.ModelKernelArtifactReasonSourceLost,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			md := newForgerTestDeployment()
			started := meta.NewTime(now.Add(-30 * time.Second))
			var extra []ctrlcli.Object
			mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
				f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
				f.Spec.Mode = workercore.ModelDeploymentForgerModeShadow
			})

			if tc.sourceLost {
				mdf.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
					Name:             "decode",
					Phase:            workercore.ModelDeploymentForgerRolePhasePublishing,
					ActiveGeneration: 1,
				}}
				mka := newNodeStoreKernelArtifact("qwen-decode-forger-decode-gen-1", "team-a", "9", "8", func(k *workercore.ModelKernelArtifact) {
					k.Spec.Source.NodeStore.ForgerRef = workercore.ModelKernelArtifactForgerReference{
						Name: mdf.Name,
						UID:  string(mdf.UID),
					}
					ModelKernelArtifactConditionResolved.False(k, workercore.ModelKernelArtifactReasonSourceLost, "seed node lost")
				})
				extra = append(extra, mka)
			} else {
				cm, _, err := modelforger.BuildInputConfigMap(modelforger.InputConfigMapSpec{
					Forger:     mdf,
					Name:       "qwen-decode-forger-decode-gen-1-input",
					RoleName:   "decode",
					Generation: 1,
					Request: modelforger.ForgeRequest{
						Engine:           "vLLM",
						EngineVersion:    "0.19.0",
						Manufacturer:     nodefeature.ManufacturerNVIDIA,
						Architecture:     "sm_90a",
						TargetKernelKeys: []string{buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)},
						MinSpeedupRatio:  1.05,
						Atol:             1e-2,
						Rtol:             1e-2,
					},
				})
				require.NoError(t, err)
				pod := &core.Pod{
					ObjectMeta: meta.ObjectMeta{
						Namespace: "team-a",
						Name:      "qwen-decode-forger-decode-gen-1-sandbox",
						UID:       "sb-fail-uid",
					},
				}
				tc.mutatePod(pod)
				mdf.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
					Name:             "decode",
					Phase:            workercore.ModelDeploymentForgerRolePhaseForging,
					ActiveGeneration: 1,
					ActiveSandbox: &workercore.ModelDeploymentForgerSandboxStatus{
						PodName:       pod.Name,
						PodUID:        string(pod.UID),
						NodeName:      pod.Spec.NodeName,
						ConfigMapName: cm.Name,
						StartedAt:     &started,
					},
				}}
				extra = append(extra, cm, pod)
			}

			cli := newForgerTestFakeClient(append([]ctrlcli.Object{md, mdf}, extra...)...)
			r := &ModelDeploymentForgerReconciler{
				Client:        cli,
				APIReader:     cli,
				Recorder:      ctrlrecord.NewFakeRecorder(32),
				Now:           func() time.Time { return now },
				OperatorImage: "gpustack/gpustack-operator:test",
			}
			if tc.ingestCode != 0 {
				tokenFile := filepath.Join(t.TempDir(), "tok")
				require.NoError(t, os.WriteFile(tokenFile, []byte("tok"), 0o600))
				mmSrv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(tc.ingestCode)
					_ = json.NewEncoder(w).Encode(map[string]string{"reason": "InvalidSandboxOutput", "error": "bad output"})
				}))
				defer mmSrv.Close()
				h, pStr, _ := net.SplitHostPort(strings.TrimPrefix(mmSrv.URL, "https://"))
				pInt, _ := strconv.Atoi(pStr)
				ic, err := modelforger.NewIngestClient(modelforger.WithIngestTokenFile(tokenFile), modelforger.WithIngestInsecureSkipVerify(true))
				require.NoError(t, err)
				r.IngestClient = ic
				r.ResolveSeedEndpoint = func(context.Context, string) (string, int, error) { return h, pInt, nil }
			}

			req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}
			_, err := r.Reconcile(context.Background(), req)
			require.NoError(t, err)

			var got workercore.ModelDeploymentForger
			require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
			rs := findForgerRoleStatus(&got, "decode")
			require.NotNil(t, rs)
			assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
			assert.Nil(t, rs.ActiveSandbox)
			require.Len(t, rs.Generations, 1)
			assert.Equal(t, workercore.ModelDeploymentForgerGenerationOutcomeFailed, rs.Generations[0].Outcome)
			assert.Equal(t, tc.wantReason, rs.Generations[0].Reason)
		})
	}
}

func TestModelDeploymentForger_RunnerExitCodeOutcomes(t *testing.T) {
	now := time.Date(2026, 11, 27, 14, 0, 0, 0, time.UTC)
	started := meta.NewTime(now.Add(-30 * time.Second))

	const terminationMessage = "vendor mismatch: image targets amd64"

	cases := []struct {
		name         string
		exitCode     int32
		wantOutcome  workercore.ModelDeploymentForgerGenerationOutcome
		wantReason   string
		wantMisconf  bool
		wantSkippedM bool
		wantFailedM  bool
	}{
		{
			name:         "exit 1 records Skipped with RunnerNoKernel",
			exitCode:     1,
			wantOutcome:  workercore.ModelDeploymentForgerGenerationOutcomeSkipped,
			wantReason:   "RunnerNoKernel",
			wantSkippedM: true,
		},
		{
			name:        "exit 2 records RunnerFailed and sets RunnerMisconfigured",
			exitCode:    2,
			wantOutcome: workercore.ModelDeploymentForgerGenerationOutcomeFailed,
			wantReason:  "RunnerFailed",
			wantMisconf: true,
			wantFailedM: true,
		},
		{
			name:        "exit 3 records RunnerFailed and sets RunnerMisconfigured",
			exitCode:    3,
			wantOutcome: workercore.ModelDeploymentForgerGenerationOutcomeFailed,
			wantReason:  "RunnerFailed",
			wantMisconf: true,
			wantFailedM: true,
		},
		{
			name:        "exit 7 records RunnerFailed without RunnerMisconfigured",
			exitCode:    7,
			wantOutcome: workercore.ModelDeploymentForgerGenerationOutcomeFailed,
			wantReason:  "RunnerFailed",
			wantFailedM: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			md := newForgerTestDeployment()
			mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
				f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
				f.Spec.Mode = workercore.ModelDeploymentForgerModeShadow
				f.Spec.Sandbox.RunnerMode = workercore.ModelDeploymentForgerRunnerModeExternal
				f.Spec.Sandbox.Runner = &workercore.ModelDeploymentForgerSandboxRunner{
					Image: "registry.local/forge-runner:v1",
				}
			})

			cm, _, err := modelforger.BuildInputConfigMap(modelforger.InputConfigMapSpec{
				Forger:     mdf,
				Name:       "qwen-decode-forger-decode-gen-1-input",
				RoleName:   "decode",
				Generation: 1,
				Request: modelforger.ForgeRequest{
					Engine:           "vLLM",
					EngineVersion:    "0.19.0",
					Manufacturer:     nodefeature.ManufacturerNVIDIA,
					Architecture:     "sm_90a",
					TargetKernelKeys: []string{buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)},
					MinSpeedupRatio:  1.05,
					Atol:             1e-2,
					Rtol:             1e-2,
				},
			})
			require.NoError(t, err)
			pod := &core.Pod{
				ObjectMeta: meta.ObjectMeta{
					Namespace: "team-a",
					Name:      "qwen-decode-forger-decode-gen-1-sandbox",
					UID:       "sb-exit-uid",
				},
				Spec: core.PodSpec{NodeName: "node-0"},
				Status: core.PodStatus{
					Phase: core.PodFailed,
					InitContainerStatuses: []core.ContainerStatus{{
						Name:  modelforger.RunnerContainerName,
						State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: tc.exitCode, Message: terminationMessage}},
					}},
				},
			}
			mdf.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
				Name:             "decode",
				Phase:            workercore.ModelDeploymentForgerRolePhaseForging,
				ActiveGeneration: 1,
				ActiveSandbox: &workercore.ModelDeploymentForgerSandboxStatus{
					PodName:       pod.Name,
					PodUID:        string(pod.UID),
					NodeName:      pod.Spec.NodeName,
					ConfigMapName: cm.Name,
					StartedAt:     &started,
				},
			}}

			cli := newForgerTestFakeClient(md, mdf, cm, pod)
			r := &ModelDeploymentForgerReconciler{
				Client:        cli,
				APIReader:     cli,
				Recorder:      ctrlrecord.NewFakeRecorder(32),
				Now:           func() time.Time { return now },
				OperatorImage: "gpustack/gpustack-operator:test",
			}

			skippedBefore := testutil.ToFloat64(ForgerPromotionsTotal.WithLabelValues(forgerPromotionOutcomeSkipped))
			failedBefore := testutil.ToFloat64(ForgerPromotionsTotal.WithLabelValues(forgerPromotionOutcomeFailed))

			req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}
			_, err = r.Reconcile(context.Background(), req)
			require.NoError(t, err)

			var got workercore.ModelDeploymentForger
			require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
			rs := findForgerRoleStatus(&got, "decode")
			require.NotNil(t, rs)
			assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
			assert.Nil(t, rs.ActiveSandbox)
			require.Len(t, rs.Generations, 1)
			assert.Equal(t, tc.wantOutcome, rs.Generations[0].Outcome)
			assert.Equal(t, tc.wantReason, rs.Generations[0].Reason)
			assert.Equal(t, fmt.Sprintf("forge-runner exited with code %d: %s", tc.exitCode, terminationMessage),
				rs.Generations[0].Message)

			cond := findForgerCondition(&got, workercore.ModelDeploymentForgerConditionTypeRunnerMisconfigured)
			if tc.wantMisconf {
				require.NotNil(t, cond)
				assert.Equal(t, meta.ConditionTrue, cond.Status)
				assert.Equal(t, workercore.ModelDeploymentForgerReasonRunnerMisconfigured, cond.Reason)
				assert.Equal(t,
					fmt.Sprintf("runner %s exited with code %d: %s; change spec.sandbox.runner to resume",
						forgerRunnerFingerprint(mdf), tc.exitCode, terminationMessage),
					cond.Message)
			} else {
				assert.Nil(t, cond)
			}

			if tc.wantSkippedM {
				assert.Equal(t, skippedBefore+1, testutil.ToFloat64(ForgerPromotionsTotal.WithLabelValues(forgerPromotionOutcomeSkipped)))
				assert.Equal(t, failedBefore, testutil.ToFloat64(ForgerPromotionsTotal.WithLabelValues(forgerPromotionOutcomeFailed)))
			}
			if tc.wantFailedM {
				assert.Equal(t, failedBefore+1, testutil.ToFloat64(ForgerPromotionsTotal.WithLabelValues(forgerPromotionOutcomeFailed)))
			}

			var sbPods core.PodList
			require.NoError(t, cli.List(context.Background(), &sbPods,
				ctrlcli.InNamespace(md.Namespace),
				ctrlcli.MatchingLabels{
					modelforger.SandboxLabelName:     "model-deployment-forger",
					modelforger.SandboxLabelInstance: modelforger.SafeLabelValue(mdf.Name),
				},
			))
			assert.Empty(t, sbPods.Items, "failed sandbox pod must be deleted")
		})
	}
}

func TestForgerTerminationMessageAndConditionHelpers(t *testing.T) {
	t.Run("forgerTrimTerminationMessage keeps the last non-empty line and caps length", func(t *testing.T) {
		assert.Empty(t, forgerTrimTerminationMessage(""))
		assert.Empty(t, forgerTrimTerminationMessage("\n\n"))
		assert.Equal(t, "no kernel emitted", forgerTrimTerminationMessage("  no kernel emitted  "))
		assert.Equal(
			t,
			"RuntimeError: CUDA out of memory",
			forgerTrimTerminationMessage("Traceback (most recent call last):\n  RuntimeError: CUDA out of memory\n\n"),
		)
		long := strings.Repeat("a", forgerTerminationMessageLimit+10)
		assert.Equal(t, strings.Repeat("a", forgerTerminationMessageLimit)+"...", forgerTrimTerminationMessage(long))
	})

	t.Run("forgerRunnerMisconfiguredMessage round-trips its fingerprint", func(t *testing.T) {
		msg := forgerRunnerMisconfiguredMessage("0123456789abcdef", 3, "vendor mismatch")
		assert.Equal(t, "runner 0123456789abcdef exited with code 3: vendor mismatch; change spec.sandbox.runner to resume", msg)

		fp, ok := forgerParseRunnerMisconfiguredFingerprint(msg)
		assert.True(t, ok)
		assert.Equal(t, "0123456789abcdef", fp)

		_, ok = forgerParseRunnerMisconfiguredFingerprint("forge-runner exited with code 3: vendor mismatch")
		assert.False(t, ok)
		_, ok = forgerParseRunnerMisconfiguredFingerprint("runner 0123456789abcdef crashed")
		assert.False(t, ok)
		_, ok = forgerParseRunnerMisconfiguredFingerprint("")
		assert.False(t, ok)
	})
}

func TestModelDeploymentForger_RunnerMisconfiguredPauseAndRelease(t *testing.T) {
	now := time.Date(2026, 11, 27, 20, 0, 0, 0, time.UTC)
	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	ms := newMockSentinelServer(t, key1)
	payload := ms.ProbePayload

	node0 := newForgerTestNode("node-0")
	md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		d.Spec.Roles[0].Replicas = 1
	})
	mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
		f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
		f.Spec.Mode = workercore.ModelDeploymentForgerModeShadow
		f.Spec.Probe.MinActiveRequests = ptr.To[int32](0)
		f.Spec.Sandbox.RunnerMode = workercore.ModelDeploymentForgerRunnerModeExternal
		f.Spec.Sandbox.Runner = &workercore.ModelDeploymentForgerSandboxRunner{
			Image: "registry.local/forge-runner:v1",
		}
	})

	leaderPod := &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Namespace: md.Namespace,
			Name:      "qwen-pd-decode-0",
			UID:       "leader-q-uid",
			Labels: map[string]string{
				modelDeploymentLabelKeyName:        modelDeploymentLabelValueName,
				modelDeploymentLabelKeyInstance:    md.Name,
				modelDeploymentLabelKeyComponent:   "decode",
				modelDeploymentReplicaOrdinalLabel: "0",
			},
		},
		Spec: core.PodSpec{NodeName: "node-0", Containers: []core.Container{{Name: modelDeploymentMainContainerName}}},
	}

	cli := newForgerTestFakeClient(node0, md, mdf, leaderPod)
	markServingPodReadyEligible(t, cli, leaderPod, "node-0", "10.0.0.10", 8000)

	r := &ModelDeploymentForgerReconciler{
		Client:        cli,
		APIReader:     cli,
		Recorder:      ctrlrecord.NewFakeRecorder(32),
		Now:           func() time.Time { return now },
		OperatorImage: "gpustack/gpustack-operator:test",
		ProbeClient: &stubProbeClient{
			readyResp: &runtimecontrol.ReadyResponse{Ready: true, BootID: "b1"},
			startResp: &runtimecontrol.ProbeResponse{State: runtimecontrol.ProbeStateCompleted, BootID: "b1", Payload: payload},
		},
	}
	req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}

	// Drive gen-1 from Idle to a live sandbox.
	_, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)

	var live workercore.ModelDeploymentForger
	require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &live))
	rs := findForgerRoleStatus(&live, "decode")
	require.NotNil(t, rs)
	require.NotNil(t, rs.ActiveSandbox, "gen-1 sandbox must exist before failing the runner")

	// Fail the runner with exit 3 and a one-line reason.
	sbKey := types.NamespacedName{Namespace: md.Namespace, Name: rs.ActiveSandbox.PodName}
	var sbPod core.Pod
	require.NoError(t, cli.Get(context.Background(), sbKey, &sbPod))
	sbPod.Spec.NodeName = "node-0"
	require.NoError(t, cli.Update(context.Background(), &sbPod))
	require.NoError(t, cli.Get(context.Background(), sbKey, &sbPod))
	sbPod.Status.Phase = core.PodFailed
	sbPod.Status.InitContainerStatuses = []core.ContainerStatus{{
		Name:  modelforger.RunnerContainerName,
		State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 3, Message: "vendor mismatch: image targets amd64"}},
	}}
	require.NoError(t, cli.Status().Update(context.Background(), &sbPod))

	_, err = r.Reconcile(context.Background(), req)
	require.NoError(t, err)

	require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &live))
	rs = findForgerRoleStatus(&live, "decode")
	require.NotNil(t, rs)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
	assert.Nil(t, rs.ActiveSandbox)
	require.Len(t, rs.Generations, 1)
	assert.Equal(t, workercore.ModelDeploymentForgerGenerationOutcomeFailed, rs.Generations[0].Outcome)
	assert.Equal(t, "RunnerFailed", rs.Generations[0].Reason)
	cond := findForgerCondition(&live, workercore.ModelDeploymentForgerConditionTypeRunnerMisconfigured)
	require.NotNil(t, cond)
	assert.Equal(t, meta.ConditionTrue, cond.Status)

	// While the runner fingerprint is unchanged, no new sandbox appears.
	now = now.Add(700 * time.Second)
	for range 2 {
		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)
	}

	require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &live))
	rs = findForgerRoleStatus(&live, "decode")
	require.NotNil(t, rs)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
	assert.Nil(t, rs.ActiveSandbox)
	require.Len(t, rs.Generations, 1, "a paused role must not record new generations")
	cond = findForgerCondition(&live, workercore.ModelDeploymentForgerConditionTypeRunnerMisconfigured)
	require.NotNil(t, cond)
	assert.Equal(t, meta.ConditionTrue, cond.Status)

	var sbPods core.PodList
	require.NoError(t, cli.List(context.Background(), &sbPods,
		ctrlcli.InNamespace(md.Namespace),
		ctrlcli.MatchingLabels{
			modelforger.SandboxLabelName:     "model-deployment-forger",
			modelforger.SandboxLabelInstance: modelforger.SafeLabelValue(mdf.Name),
		},
	))
	assert.Empty(t, sbPods.Items, "no sandbox pod while the misconfigured runner fingerprint is unchanged")
	var sbCMs core.ConfigMapList
	require.NoError(t, cli.List(context.Background(), &sbCMs,
		ctrlcli.InNamespace(md.Namespace),
		ctrlcli.MatchingLabels{
			modelforger.SandboxLabelName:     "model-deployment-forger",
			modelforger.SandboxLabelInstance: modelforger.SafeLabelValue(mdf.Name),
		},
	))
	assert.Empty(t, sbCMs.Items, "no sandbox ConfigMap while the misconfigured runner fingerprint is unchanged")

	// Changing the runner fingerprint releases the pause and resumes forging.
	require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &live))
	live.Spec.Sandbox.Runner.Image = "registry.local/forge-runner:v2"
	live.Generation++
	require.NoError(t, cli.Update(context.Background(), &live))

	_, err = r.Reconcile(context.Background(), req)
	require.NoError(t, err)

	require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &live))
	rs = findForgerRoleStatus(&live, "decode")
	require.NotNil(t, rs)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseForging, rs.Phase)
	require.NotNil(t, rs.ActiveSandbox, "a changed runner fingerprint must resume forging")
	assert.Equal(t, int64(2), rs.ActiveGeneration)
	cond = findForgerCondition(&live, workercore.ModelDeploymentForgerConditionTypeRunnerMisconfigured)
	require.NotNil(t, cond)
	assert.Equal(t, meta.ConditionFalse, cond.Status)
	assert.Equal(t, workercore.ModelDeploymentForgerReasonRunnerReconfigured, cond.Reason)

	require.NoError(t, cli.List(context.Background(), &sbPods,
		ctrlcli.InNamespace(md.Namespace),
		ctrlcli.MatchingLabels{
			modelforger.SandboxLabelName:     "model-deployment-forger",
			modelforger.SandboxLabelInstance: modelforger.SafeLabelValue(mdf.Name),
		},
	))
	require.Len(t, sbPods.Items, 1, "the released pass must create the gen-2 sandbox pod")
}

func TestModelDeploymentForger_RunnerMisconfiguredPauseHoldsMidProbeRole(t *testing.T) {
	now := time.Date(2026, 11, 27, 21, 0, 0, 0, time.UTC)
	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	ms := newMockSentinelServer(t, key1)
	payload := ms.ProbePayload

	node0 := newForgerTestNode("node-0")
	md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		prefillRole := d.Spec.Roles[0].DeepCopy()
		prefillRole.Name = "prefill"
		prefillRole.Kind = workercore.ModelDeploymentRoleKindPrefill
		prefillRole.Replicas = 1
		decodeRole := d.Spec.Roles[0].DeepCopy()
		decodeRole.Name = "decode"
		decodeRole.Kind = workercore.ModelDeploymentRoleKindDecode
		decodeRole.Replicas = 1
		d.Spec.Roles = []workercore.ModelDeploymentRole{*decodeRole, *prefillRole}
	})
	mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
		f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
		f.Spec.Mode = workercore.ModelDeploymentForgerModeShadow
		f.Spec.Probe.MinActiveRequests = ptr.To[int32](0)
		f.Spec.Sandbox.RunnerMode = workercore.ModelDeploymentForgerRunnerModeExternal
		f.Spec.Sandbox.Runner = &workercore.ModelDeploymentForgerSandboxRunner{
			Image: "registry.local/forge-runner:v1",
		}
		f.Spec.Roles = []workercore.ModelDeploymentForgerRoleSpec{
			{Name: "decode", MaxKernelsPerGeneration: 4, MinSpeedupRatio: "1.05"},
			{Name: "prefill", MaxKernelsPerGeneration: 4, MinSpeedupRatio: "1.05"},
		}
	})

	started := meta.NewTime(now.Add(-30 * time.Second))
	decodeSbPod := &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Namespace: "team-a",
			Name:      "qwen-decode-forger-decode-gen-1-sandbox",
			UID:       "sb-midprobe-uid",
			Labels: map[string]string{
				modelforger.SandboxLabelName:       "model-deployment-forger",
				modelforger.SandboxLabelInstance:   modelforger.SafeLabelValue(mdf.Name),
				modelforger.SandboxLabelRole:       "decode",
				modelforger.SandboxLabelGeneration: "1",
			},
		},
		Spec: core.PodSpec{NodeName: "node-0"},
		Status: core.PodStatus{
			Phase: core.PodFailed,
			InitContainerStatuses: []core.ContainerStatus{{
				Name:  modelforger.RunnerContainerName,
				State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 3, Message: "vendor mismatch: image targets amd64"}},
			}},
		},
	}
	mdf.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{
		{
			Name:             "decode",
			Phase:            workercore.ModelDeploymentForgerRolePhaseForging,
			ActiveGeneration: 1,
			ActiveSandbox: &workercore.ModelDeploymentForgerSandboxStatus{
				PodName:   decodeSbPod.Name,
				PodUID:    string(decodeSbPod.UID),
				NodeName:  "node-0",
				StartedAt: &started,
			},
		},
		{
			Name:  "prefill",
			Phase: workercore.ModelDeploymentForgerRolePhaseProbing,
		},
	}

	decodePod := &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Namespace: md.Namespace,
			Name:      "qwen-pd-decode-0",
			UID:       "leader-decode-uid",
			Labels: map[string]string{
				modelDeploymentLabelKeyName:        modelDeploymentLabelValueName,
				modelDeploymentLabelKeyInstance:    md.Name,
				modelDeploymentLabelKeyComponent:   "decode",
				modelDeploymentReplicaOrdinalLabel: "0",
			},
		},
		Spec: core.PodSpec{NodeName: "node-0", Containers: []core.Container{{Name: modelDeploymentMainContainerName}}},
	}
	prefillPod := &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Namespace: md.Namespace,
			Name:      "qwen-pd-prefill-0",
			UID:       "leader-prefill-uid",
			Labels: map[string]string{
				modelDeploymentLabelKeyName:        modelDeploymentLabelValueName,
				modelDeploymentLabelKeyInstance:    md.Name,
				modelDeploymentLabelKeyComponent:   "prefill",
				modelDeploymentReplicaOrdinalLabel: "0",
			},
		},
		Spec: core.PodSpec{NodeName: "node-0", Containers: []core.Container{{Name: modelDeploymentMainContainerName}}},
	}

	cli := newForgerTestFakeClient(node0, md, mdf, decodeSbPod, decodePod, prefillPod)
	markServingPodReadyEligible(t, cli, decodePod, "node-0", "10.0.0.10", 8000)
	markServingPodReadyEligible(t, cli, prefillPod, "node-0", "10.0.0.11", 8000)

	completed := &runtimecontrol.ProbeResponse{State: runtimecontrol.ProbeStateCompleted, BootID: "b1", Payload: payload}
	r := &ModelDeploymentForgerReconciler{
		Client:        cli,
		APIReader:     cli,
		Recorder:      ctrlrecord.NewFakeRecorder(32),
		Now:           func() time.Time { return now },
		OperatorImage: "gpustack/gpustack-operator:test",
		ProbeClient: &stubProbeClient{
			readyResp: &runtimecontrol.ReadyResponse{Ready: true, BootID: "b1"},
			getResp:   completed,
			startResp: completed,
		},
	}
	req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}

	// Role A fails with exit 3 while role B sits mid-probe with a completed probe.
	_, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)

	var live workercore.ModelDeploymentForger
	require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &live))
	decodeRS := findForgerRoleStatus(&live, "decode")
	require.NotNil(t, decodeRS)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, decodeRS.Phase)
	assert.Nil(t, decodeRS.ActiveSandbox)
	require.Len(t, decodeRS.Generations, 1)
	assert.Equal(t, workercore.ModelDeploymentForgerGenerationOutcomeFailed, decodeRS.Generations[0].Outcome)
	cond := findForgerCondition(&live, workercore.ModelDeploymentForgerConditionTypeRunnerMisconfigured)
	require.NotNil(t, cond)
	assert.Equal(t, meta.ConditionTrue, cond.Status)

	prefillRS := findForgerRoleStatus(&live, "prefill")
	require.NotNil(t, prefillRS)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, prefillRS.Phase,
		"a mid-probe role must not launch a sandbox while the runner is misconfigured")
	assert.Nil(t, prefillRS.ActiveSandbox)
	assert.Empty(t, prefillRS.Generations, "the gated launch must not record a generation")

	var sbPods core.PodList
	require.NoError(t, cli.List(context.Background(), &sbPods,
		ctrlcli.InNamespace(md.Namespace),
		ctrlcli.MatchingLabels{
			modelforger.SandboxLabelName:     "model-deployment-forger",
			modelforger.SandboxLabelInstance: modelforger.SafeLabelValue(mdf.Name),
		},
	))
	assert.Empty(t, sbPods.Items, "no sandbox pod for any role while the runner is misconfigured")

	// A fingerprint change releases every role: B's launch proceeds.
	now = now.Add(700 * time.Second)
	require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &live))
	live.Spec.Sandbox.Runner.Image = "registry.local/forge-runner:v2"
	live.Generation++
	require.NoError(t, cli.Update(context.Background(), &live))

	_, err = r.Reconcile(context.Background(), req)
	require.NoError(t, err)

	require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &live))
	prefillRS = findForgerRoleStatus(&live, "prefill")
	require.NotNil(t, prefillRS)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseForging, prefillRS.Phase,
		"a changed runner fingerprint must let the mid-probe role launch")
	require.NotNil(t, prefillRS.ActiveSandbox)
	cond = findForgerCondition(&live, workercore.ModelDeploymentForgerConditionTypeRunnerMisconfigured)
	require.NotNil(t, cond)
	assert.Equal(t, meta.ConditionFalse, cond.Status)
	assert.Equal(t, workercore.ModelDeploymentForgerReasonRunnerReconfigured, cond.Reason)

	require.NoError(t, cli.List(context.Background(), &sbPods,
		ctrlcli.InNamespace(md.Namespace),
		ctrlcli.MatchingLabels{
			modelforger.SandboxLabelName:     "model-deployment-forger",
			modelforger.SandboxLabelInstance: modelforger.SafeLabelValue(mdf.Name),
			modelforger.SandboxLabelRole:     "prefill",
		},
	))
	assert.NotEmpty(t, sbPods.Items, "the released mid-probe role must get its sandbox pod")
}

func TestModelDeploymentForger_RunnerMisconfiguredUnparseableMessageReleases(t *testing.T) {
	now := time.Date(2026, 11, 27, 22, 0, 0, 0, time.UTC)
	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	ms := newMockSentinelServer(t, key1)
	payload := ms.ProbePayload

	node0 := newForgerTestNode("node-0")
	md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		d.Spec.Roles[0].Replicas = 1
	})
	mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
		f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
		f.Spec.Mode = workercore.ModelDeploymentForgerModeShadow
		f.Spec.Probe.MinActiveRequests = ptr.To[int32](0)
		f.Spec.Sandbox.RunnerMode = workercore.ModelDeploymentForgerRunnerModeExternal
		f.Spec.Sandbox.Runner = &workercore.ModelDeploymentForgerSandboxRunner{
			Image: "registry.local/forge-runner:v1",
		}
	})
	// A condition whose message predates or corrupts the recorded format must not pin the forger.
	mdf.Status.Conditions = []gpustack.Condition{{
		Type:               workercore.ModelDeploymentForgerConditionTypeRunnerMisconfigured,
		Status:             meta.ConditionTrue,
		LastTransitionTime: meta.NewTime(now.Add(-time.Hour)),
		Reason:             workercore.ModelDeploymentForgerReasonRunnerMisconfigured,
		Message:            "stale condition without the recorded format",
	}}

	leaderPod := &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Namespace: md.Namespace,
			Name:      "qwen-pd-decode-0",
			UID:       "leader-open-uid",
			Labels: map[string]string{
				modelDeploymentLabelKeyName:        modelDeploymentLabelValueName,
				modelDeploymentLabelKeyInstance:    md.Name,
				modelDeploymentLabelKeyComponent:   "decode",
				modelDeploymentReplicaOrdinalLabel: "0",
			},
		},
		Spec: core.PodSpec{NodeName: "node-0", Containers: []core.Container{{Name: modelDeploymentMainContainerName}}},
	}

	cli := newForgerTestFakeClient(node0, md, mdf, leaderPod)
	markServingPodReadyEligible(t, cli, leaderPod, "node-0", "10.0.0.10", 8000)

	r := &ModelDeploymentForgerReconciler{
		Client:        cli,
		APIReader:     cli,
		Recorder:      ctrlrecord.NewFakeRecorder(32),
		Now:           func() time.Time { return now },
		OperatorImage: "gpustack/gpustack-operator:test",
		ProbeClient: &stubProbeClient{
			readyResp: &runtimecontrol.ReadyResponse{Ready: true, BootID: "b1"},
			startResp: &runtimecontrol.ProbeResponse{State: runtimecontrol.ProbeStateCompleted, BootID: "b1", Payload: payload},
		},
	}
	req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}

	// The unparseable message releases the hold and forging proceeds.
	_, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)

	var live workercore.ModelDeploymentForger
	require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &live))
	rs := findForgerRoleStatus(&live, "decode")
	require.NotNil(t, rs)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseForging, rs.Phase)
	require.NotNil(t, rs.ActiveSandbox, "an unparseable condition must release the hold")
	cond := findForgerCondition(&live, workercore.ModelDeploymentForgerConditionTypeRunnerMisconfigured)
	require.NotNil(t, cond)
	assert.Equal(t, meta.ConditionFalse, cond.Status)
	assert.Equal(t, workercore.ModelDeploymentForgerReasonRunnerReconfigured, cond.Reason)

	// The next exit 2 re-records the condition in the parseable format.
	sbKey := types.NamespacedName{Namespace: md.Namespace, Name: rs.ActiveSandbox.PodName}
	var sbPod core.Pod
	require.NoError(t, cli.Get(context.Background(), sbKey, &sbPod))
	sbPod.Spec.NodeName = "node-0"
	require.NoError(t, cli.Update(context.Background(), &sbPod))
	require.NoError(t, cli.Get(context.Background(), sbKey, &sbPod))
	sbPod.Status.Phase = core.PodFailed
	sbPod.Status.InitContainerStatuses = []core.ContainerStatus{{
		Name:  modelforger.RunnerContainerName,
		State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 2, Message: "invalid input: LOOPWRIGHT_MODEL unset"}},
	}}
	require.NoError(t, cli.Status().Update(context.Background(), &sbPod))

	now = now.Add(700 * time.Second)
	_, err = r.Reconcile(context.Background(), req)
	require.NoError(t, err)

	require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &live))
	rs = findForgerRoleStatus(&live, "decode")
	require.NotNil(t, rs)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
	require.Len(t, rs.Generations, 1)
	assert.Equal(t, workercore.ModelDeploymentForgerGenerationOutcomeFailed, rs.Generations[0].Outcome)
	cond = findForgerCondition(&live, workercore.ModelDeploymentForgerConditionTypeRunnerMisconfigured)
	require.NotNil(t, cond)
	assert.Equal(t, meta.ConditionTrue, cond.Status)
	assert.Equal(t,
		fmt.Sprintf("runner %s exited with code 2: invalid input: LOOPWRIGHT_MODEL unset; change spec.sandbox.runner to resume", forgerRunnerFingerprint(mdf)),
		cond.Message)
}

func TestModelDeploymentForger_MultiControllerClosedLoopIntegration(t *testing.T) {
	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	key2 := buildTestKernelKey(t, modelkernelkey.OpFamilyRopeKVAppend, 4096)
	key3 := buildTestKernelKey(t, modelkernelkey.OpFamilyActivationQuant, 4096)

	sentinel := newMockSentinelServer(t, key1)
	curNow := time.Date(2026, 11, 27, 15, 0, 0, 0, time.UTC)

	tokenFile := filepath.Join(t.TempDir(), "projected-ingest-token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("worker-ingest-jwt"), 0o600))

	node0 := newForgerTestNode("node-0")
	node1 := newForgerTestNode("node-1")
	nms0 := &workercore.NodeModelStore{
		ObjectMeta: meta.ObjectMeta{Name: "node-0"},
		Spec:       workercore.NodeModelStoreSpec{PeerSyncEnabled: ptr.To(true)},
	}
	nms1 := &workercore.NodeModelStore{
		ObjectMeta: meta.ObjectMeta{Name: "node-1"},
		Spec:       workercore.NodeModelStoreSpec{PeerSyncEnabled: ptr.To(true)},
	}

	md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		d.Spec.Roles[0].Replicas = 2
	})
	mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
		f.Spec.Mode = workercore.ModelDeploymentForgerModeActive
		f.Spec.Rollout.MaxRetainedGenerations = 1
		f.Spec.Rollout.FailureTimeoutSeconds = 300
	})
	scaler := &workercore.ModelDeploymentScaler{
		ObjectMeta: meta.ObjectMeta{
			Namespace:  "team-a",
			Name:       "qwen-scaler",
			UID:        "scaler-uid-coexist",
			Generation: 1,
		},
		Spec: workercore.ModelDeploymentScalerSpec{
			TargetRef: workercore.ModelDeploymentScalerTargetReference{Name: md.Name},
			Mode:      workercore.ModelDeploymentScalerModeActive,
			Roles: []workercore.ModelDeploymentScalerRoleBounds{{
				Name:        "decode",
				MinReplicas: 2,
				MaxReplicas: 3,
			}},
			Algorithm: workercore.ModelDeploymentScalerAlgorithmSpec{
				Type: workercore.ModelDeploymentScalerAlgorithmTypeProportional,
				Proportional: &workercore.ModelDeploymentScalerProportionalSpec{
					Metric: workercore.ModelDeploymentScalerProportionalMetricRunningRequests,
					RoleTargets: []workercore.ModelDeploymentScalerRoleTarget{
						{Name: "decode", Target: resource.MustParse("1")},
					},
				},
			},
		},
	}

	var mmSeq atomic.Int32
	var cli ctrlcli.Client

	mmTLS := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer worker-ingest-jwt", r.Header.Get("Authorization"))
		var ireq modelstore.IngestTreeRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&ireq))

		var checkMDF workercore.ModelDeploymentForger
		require.NoError(t, cli.Get(context.Background(), types.NamespacedName{Namespace: ireq.Namespace, Name: ireq.ForgerName}, &checkMDF))
		rs := findForgerRoleStatus(&checkMDF, "decode")
		require.NotNil(t, rs)
		require.NotNil(t, rs.ActiveSandbox)
		assert.Equal(t, ireq.PodUID, rs.ActiveSandbox.PodUID)

		idx := int(mmSeq.Add(1))
		manifestDigest := fmt.Sprintf("sha256:%064x", idx)
		dispatchDigest := fmt.Sprintf("sha256:%064x", idx+100)

		var storeObj workercore.NodeModelStore
		require.NoError(t, cli.Get(context.Background(), types.NamespacedName{Name: "node-0"}, &storeObj))
		storeObj.Status.Models = append(storeObj.Status.Models, workercore.NodeModelStoreModel{
			Digest:    manifestDigest,
			State:     workercore.NodeModelStoreModelStateReady,
			SizeBytes: 16384,
			Source:    workercore.NodeModelStoreModelSourceForge,
		})
		require.NoError(t, cli.Status().Update(context.Background(), &storeObj))

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(modelstore.IngestTreeResponse{
			ManifestDigest:         manifestDigest,
			DispatchManifestDigest: dispatchDigest,
			SizeBytes:              16384,
			FileCount:              4,
			SeedNode:               "node-0",
		})
	}))
	defer mmTLS.Close()
	mmHost, mmPortStr, err := net.SplitHostPort(strings.TrimPrefix(mmTLS.URL, "https://"))
	require.NoError(t, err)
	mmPort, err := strconv.Atoi(mmPortStr)
	require.NoError(t, err)

	mmPod := &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Namespace: kuberess.SystemNamespaceName,
			Name:      "gpustack-model-manager-node-0",
			Labels: map[string]string{
				deviceplugin.ComponentLabelKey: modelstore.PluginComponent,
			},
		},
		Spec: core.PodSpec{
			NodeName: "node-0",
			Containers: []core.Container{{
				Name: "main",
				Ports: []core.ContainerPort{{
					Name:          modelstore.PluginSecurePortName,
					ContainerPort: int32(mmPort),
				}},
			}},
		},
		Status: core.PodStatus{
			Phase:      core.PodRunning,
			PodIP:      mmHost,
			Conditions: []core.PodCondition{{Type: core.PodReady, Status: core.ConditionTrue}},
		},
	}

	cli = newForgerTestFakeClient(node0, node1, nms0, nms1, mmPod, md, mdf, scaler)

	ingestCli, err := modelforger.NewIngestClient(
		modelforger.WithIngestTokenFile(tokenFile),
		modelforger.WithIngestInsecureSkipVerify(true),
	)
	require.NoError(t, err)

	resolvePodSentinelTarget := func(_ context.Context, _ *workercore.ModelDeployment, _ *workercore.ModelDeploymentRole, pod *core.Pod) (runtimecontrol.Target, error) {
		return runtimecontrol.Target{Scheme: "http", Host: sentinel.Host, Port: sentinel.Port}, nil
	}

	mdRec := &ModelDeploymentReconciler{
		Client:               cli,
		APIReader:            cli,
		Recorder:             ctrlrecord.NewFakeRecorder(128),
		clock:                func() time.Time { return curNow },
		runtimeControlTarget: resolvePodSentinelTarget,
		KernelRuntimeReader: func(ctx context.Context, _ *workercore.ModelDeployment, _ *workercore.ModelDeploymentRole, pod *core.Pod, _ runtimecontrol.Target) (*ModelDeploymentKernelRuntimeState, error) {
			artifactName := ""
			if src := modelDeploymentPodKernelVolumeSource(pod); src != nil && src.CSI != nil {
				artifactName = src.CSI.VolumeAttributes[modelstore.VolumeAttrArtifact]
			}
			sentinel.mu.Lock()
			st, ok := sentinel.PodRuntimeByKernel[artifactName]
			sentinel.mu.Unlock()
			if ok {
				return &ModelDeploymentKernelRuntimeState{
					BootID:                 st.BootID,
					Ready:                  st.Ready,
					DispatchManifestDigest: st.DispatchManifestDigest,
					LoadedKernelKeys:       slices.Clone(st.LoadedKernelKeys),
					KernelLoadError:        st.KernelLoadError,
				}, nil
			}
			return &ModelDeploymentKernelRuntimeState{BootID: sentinel.BootID, Ready: true}, nil
		},
	}
	mkaRec := &ModelKernelArtifactReconciler{
		Client:   cli,
		Recorder: ctrlrecord.NewFakeRecorder(64),
		Now:      func() time.Time { return curNow },
	}
	pfRec := &ModelPrefetchReconciler{
		Client:   cli,
		Recorder: ctrlrecord.NewFakeRecorder(64),
		Now:      func() time.Time { return curNow },
	}
	scalerRec := &ModelDeploymentScalerReconciler{
		Client:    cli,
		APIReader: cli,
		Recorder:  ctrlrecord.NewFakeRecorder(64),
		clock:     func() time.Time { return curNow },
		sampler:   &modelDeploymentScalerSampler{HTTPClient: defaultModelDeploymentScalerHTTPClient},
	}
	forgerRec := &ModelDeploymentForgerReconciler{
		Client:        cli,
		APIReader:     cli,
		Recorder:      ctrlrecord.NewFakeRecorder(128),
		Now:           func() time.Time { return curNow },
		IngestClient:  ingestCli,
		OperatorImage: "gpustack/gpustack-operator:test",
		ResolveSentinelTarget: func(_ context.Context, _ *workercore.ModelDeployment, _ *workercore.ModelDeploymentRole, pod *core.Pod) (runtimecontrol.Target, error) {
			artifactName := ""
			if src := modelDeploymentPodKernelVolumeSource(pod); src != nil && src.CSI != nil {
				artifactName = src.CSI.VolumeAttributes[modelstore.VolumeAttrArtifact]
			}
			sentinel.mu.Lock()
			if st, ok := sentinel.PodRuntimeByKernel[artifactName]; ok {
				sentinel.DefaultDispatchDigest = st.DispatchManifestDigest
				sentinel.DefaultLoadedKeys = slices.Clone(st.LoadedKernelKeys)
				sentinel.DefaultLoadError = st.KernelLoadError
			} else {
				sentinel.DefaultDispatchDigest = ""
				sentinel.DefaultLoadedKeys = nil
				sentinel.DefaultLoadError = ""
			}
			sentinel.mu.Unlock()
			return runtimecontrol.Target{Scheme: "http", Host: sentinel.Host, Port: sentinel.Port}, nil
		},
	}

	mdReq := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(md)}
	mdfReq := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}
	scalerReq := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(scaler)}
	pinReq := ctrlreconcile.Request{NamespacedName: ctrlcli.ObjectKey{Name: nodeModelStorePinnedRequestName}}

	admitAllDeploymentPods := func(readyNewPods bool) {
		var liveMD workercore.ModelDeployment
		require.NoError(t, cli.Get(context.Background(), mdReq.NamespacedName, &liveMD))
		var podList core.PodList
		require.NoError(t, cli.List(context.Background(), &podList,
			ctrlcli.InNamespace(md.Namespace),
			ctrlcli.MatchingLabels{modelDeploymentLabelKeyName: modelDeploymentLabelValueName},
		))
		for i := range podList.Items {
			p := podList.Items[i].DeepCopy()
			if p.DeletionTimestamp != nil {
				continue
			}
			ord, ok := modelDeploymentPodOrdinal(p)
			if !ok {
				continue
			}
			nodeName := "node-0"
			if ord%2 == 1 {
				nodeName = "node-1"
			}
			if readyNewPods && !podIsReady(p) {
				markServingPodReadyEligible(t, cli, p, nodeName, sentinel.Host, sentinel.Port)
			}
			wl := admit(composeReplicaGroup(&liveMD, "decode", ord, []*core.Pod{p}))
			var existingWL kueue.Workload
			if err := cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(wl), &existingWL); kerrors.IsNotFound(err) {
				require.NoError(t, cli.Create(context.Background(), wl))
			} else if err == nil {
				wl.ResourceVersion = existingWL.ResourceVersion
				wl.UID = existingWL.UID
				_ = cli.Update(context.Background(), wl)
				_ = cli.Status().Update(context.Background(), wl)
			}
		}
	}

	completeActiveSandbox := func() {
		var curMDF workercore.ModelDeploymentForger
		require.NoError(t, cli.Get(context.Background(), mdfReq.NamespacedName, &curMDF))
		rs := findForgerRoleStatus(&curMDF, "decode")
		require.NotNil(t, rs)
		require.NotNil(t, rs.ActiveSandbox)
		sbKey := types.NamespacedName{Namespace: md.Namespace, Name: rs.ActiveSandbox.PodName}
		var sbPod core.Pod
		require.NoError(t, cli.Get(context.Background(), sbKey, &sbPod))
		sbPod.Spec.NodeName = "node-0"
		require.NoError(t, cli.Update(context.Background(), &sbPod))
		require.NoError(t, cli.Get(context.Background(), sbKey, &sbPod))
		sbPod.Status.Phase = core.PodRunning
		sbPod.Status.InitContainerStatuses = []core.ContainerStatus{
			{Name: modelforger.RunnerContainerName, State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 0}}},
			{Name: modelforger.VerifierContainerName, State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 0}}},
		}
		require.NoError(t, cli.Status().Update(context.Background(), &sbPod))
	}

	// Bring up initial 2 stock replicas + bind ModelDeploymentScaler simultaneously.
	_, err = mdRec.Reconcile(context.Background(), mdReq)
	require.NoError(t, err)
	admitAllDeploymentPods(true)
	_, err = mdRec.Reconcile(context.Background(), mdReq)
	require.NoError(t, err)

	_, err = scalerRec.Reconcile(context.Background(), scalerReq)
	require.NoError(t, err)
	_, err = scalerRec.Reconcile(context.Background(), scalerReq)
	require.NoError(t, err)

	// Step A: Drive gen-1 from Idle -> Probing -> Forging -> Publishing -> Promoting.
	for range 3 {
		_, err = forgerRec.Reconcile(context.Background(), mdfReq)
		require.NoError(t, err)
	}
	completeActiveSandbox()
	// Verify + Ingest + create gen-1 ModelKernelArtifact.
	_, err = forgerRec.Reconcile(context.Background(), mdfReq)
	require.NoError(t, err)

	gen1Name := "qwen-decode-forger-decode-gen-1"
	gen1Key := types.NamespacedName{Namespace: md.Namespace, Name: gen1Name}
	_, err = pfRec.Reconcile(context.Background(), pinReq)
	require.NoError(t, err)
	_, err = mkaRec.Reconcile(context.Background(), ctrl.Request{NamespacedName: gen1Key})
	require.NoError(t, err)

	var gen1MKA workercore.ModelKernelArtifact
	require.NoError(t, cli.Get(context.Background(), gen1Key, &gen1MKA))
	gen1Digest := gen1MKA.Spec.Source.NodeStore.ManifestDigest
	gen1Dispatch := gen1MKA.Spec.Source.NodeStore.DispatchManifestDigest

	sentinel.mu.Lock()
	sentinel.PodRuntimeByKernel[gen1Name] = runtimecontrol.RuntimeConfigState{
		Engine:                 "vllm",
		BootID:                 sentinel.BootID,
		Ready:                  true,
		DispatchManifestDigest: gen1Dispatch,
		LoadedKernelKeys:       []string{key1},
	}
	sentinel.mu.Unlock()

	// Promote gen-1 onto ModelDeployment (coexisting with scaler-binding!).
	_, err = forgerRec.Reconcile(context.Background(), mdfReq)
	require.NoError(t, err)

	var liveMD workercore.ModelDeployment
	require.NoError(t, cli.Get(context.Background(), mdReq.NamespacedName, &liveMD))
	require.NotNil(t, liveMD.Spec.Roles[0].KernelArtifactRef)
	assert.Equal(t, gen1Name, liveMD.Spec.Roles[0].KernelArtifactRef.Name)
	assert.NotEmpty(t, liveMD.Annotations[workercore.ModelDeploymentScalerBindingAnnotationKey],
		"scaler-binding must coexist with forger-binding")
	assert.NotEmpty(t, liveMD.Annotations[workercore.ModelDeploymentForgerBindingAnnotationKey])

	// Simulate concurrent ModelDeploymentScaler scaling Replicas 2 -> 3 mid-rollout!
	liveMD.Spec.Roles[0].Replicas = 3
	require.NoError(t, cli.Update(context.Background(), &liveMD))

	// Drive ModelDeployment readiness-gated canary rollout across all 3 replicas.
	for range 8 {
		_, err = mdRec.Reconcile(context.Background(), mdReq)
		require.NoError(t, err)
		admitAllDeploymentPods(true)
	}
	_, err = pfRec.Reconcile(context.Background(), pinReq)
	require.NoError(t, err)
	_, err = forgerRec.Reconcile(context.Background(), mdfReq)
	require.NoError(t, err)

	var curMDF workercore.ModelDeploymentForger
	require.NoError(t, cli.Get(context.Background(), mdfReq.NamespacedName, &curMDF))
	rs := findForgerRoleStatus(&curMDF, "decode")
	require.NotNil(t, rs)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
	assert.Equal(t, gen1Name, rs.ActiveKernelArtifact)
	require.Len(t, rs.Generations, 1)
	assert.Equal(t, workercore.ModelDeploymentForgerGenerationOutcomePromoted, rs.Generations[0].Outcome)

	var checkNMS0 workercore.NodeModelStore
	require.NoError(t, cli.Get(context.Background(), types.NamespacedName{Name: "node-0"}, &checkNMS0))
	assert.Contains(t, checkNMS0.Spec.Pinned, gen1Digest)

	// Step B: Advance clock past cooldown, forge gen-2, verify previousKernelArtifact pin protection during rollout,
	// then verify gen-1 pruning & unpinning once gen-2 converges (maxRetainedGenerations == 1).
	curNow = curNow.Add(700 * time.Second)
	sentinel.SetProbeSingleKey(key2, modelkernelkey.OpFamilyRopeKVAppend, "rope_kv_append_h4096")

	for range 2 {
		_, err = forgerRec.Reconcile(context.Background(), mdfReq)
		require.NoError(t, err)
	}
	completeActiveSandbox()
	_, err = forgerRec.Reconcile(context.Background(), mdfReq)
	require.NoError(t, err)

	gen2Name := "qwen-decode-forger-decode-gen-2"
	gen2Key := types.NamespacedName{Namespace: md.Namespace, Name: gen2Name}
	_, err = pfRec.Reconcile(context.Background(), pinReq)
	require.NoError(t, err)
	_, err = mkaRec.Reconcile(context.Background(), ctrl.Request{NamespacedName: gen2Key})
	require.NoError(t, err)

	var gen2MKA workercore.ModelKernelArtifact
	require.NoError(t, cli.Get(context.Background(), gen2Key, &gen2MKA))
	gen2Digest := gen2MKA.Spec.Source.NodeStore.ManifestDigest
	gen2Dispatch := gen2MKA.Spec.Source.NodeStore.DispatchManifestDigest

	sentinel.mu.Lock()
	sentinel.PodRuntimeByKernel[gen2Name] = runtimecontrol.RuntimeConfigState{
		Engine:                 "vllm",
		BootID:                 sentinel.BootID,
		Ready:                  true,
		DispatchManifestDigest: gen2Dispatch,
		LoadedKernelKeys:       []string{key2},
	}
	sentinel.mu.Unlock()

	// Start promoting gen-2 -> previousKernelArtifact must be gen-1, and BOTH digests must stay pinned!
	_, err = forgerRec.Reconcile(context.Background(), mdfReq)
	require.NoError(t, err)
	_, err = pfRec.Reconcile(context.Background(), pinReq)
	require.NoError(t, err)

	require.NoError(t, cli.Get(context.Background(), mdfReq.NamespacedName, &curMDF))
	rs = findForgerRoleStatus(&curMDF, "decode")
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhasePromoting, rs.Phase)
	assert.Equal(t, gen1Name, rs.PreviousKernelArtifact)
	require.NoError(t, cli.Get(context.Background(), types.NamespacedName{Name: "node-0"}, &checkNMS0))
	assert.Contains(t, checkNMS0.Spec.Pinned, gen1Digest, "previousKernelArtifact must stay pinned during rollout")
	assert.Contains(t, checkNMS0.Spec.Pinned, gen2Digest)

	// Converge gen-2 across all 3 replicas -> gen-1 is pruned and unpinned!
	for range 10 {
		_, err = mdRec.Reconcile(context.Background(), mdReq)
		require.NoError(t, err)
		admitAllDeploymentPods(true)
	}
	_, err = forgerRec.Reconcile(context.Background(), mdfReq)
	require.NoError(t, err)
	_, err = mkaRec.Reconcile(context.Background(), ctrl.Request{NamespacedName: gen1Key})
	require.NoError(t, err)
	_, err = pfRec.Reconcile(context.Background(), pinReq)
	require.NoError(t, err)

	assert.True(t, kerrors.IsNotFound(cli.Get(context.Background(), gen1Key, &workercore.ModelKernelArtifact{})),
		"retired gen-1 beyond maxRetainedGenerations=1 must be pruned and finalized")
	require.NoError(t, cli.Get(context.Background(), types.NamespacedName{Name: "node-0"}, &checkNMS0))
	assert.NotContains(t, checkNMS0.Spec.Pinned, gen1Digest, "pruned gen-1 digest must be unpinned from NodeModelStore")
	assert.Contains(t, checkNMS0.Spec.Pinned, gen2Digest)

	// Step C: Forge gen-3, simulate canary reporting unsupported_kernel_artifact -> auto-rollback to gen-2 + persistent quarantine!
	curNow = curNow.Add(700 * time.Second)
	sentinel.SetProbeSingleKey(key3, modelkernelkey.OpFamilyActivationQuant, "act_quant_h4096")

	for range 2 {
		_, err = forgerRec.Reconcile(context.Background(), mdfReq)
		require.NoError(t, err)
	}
	completeActiveSandbox()
	_, err = forgerRec.Reconcile(context.Background(), mdfReq)
	require.NoError(t, err)

	gen3Name := "qwen-decode-forger-decode-gen-3"
	gen3Key := types.NamespacedName{Namespace: md.Namespace, Name: gen3Name}
	_, err = pfRec.Reconcile(context.Background(), pinReq)
	require.NoError(t, err)
	_, err = mkaRec.Reconcile(context.Background(), ctrl.Request{NamespacedName: gen3Key})
	require.NoError(t, err)

	sentinel.mu.Lock()
	sentinel.PodRuntimeByKernel[gen3Name] = runtimecontrol.RuntimeConfigState{
		Engine:          "vllm",
		BootID:          sentinel.BootID,
		Ready:           false,
		KernelLoadError: "unsupported_kernel_artifact",
	}
	sentinel.mu.Unlock()

	// Promote gen-3 -> ModelDeployment creates canary replacement at highest ordinal (2) while keeping ordinals 0 & 1 on gen-2!
	_, err = forgerRec.Reconcile(context.Background(), mdfReq)
	require.NoError(t, err)
	_, err = mdRec.Reconcile(context.Background(), mdReq)
	require.NoError(t, err)
	_, err = mdRec.Reconcile(context.Background(), mdReq)
	require.NoError(t, err)
	admitAllDeploymentPods(true)

	rollbacksBefore := testutil.ToFloat64(ForgerRollbacksTotal.WithLabelValues("UnsupportedKernelArtifact"))

	// Forger detects unsupported_kernel_artifact on canary -> reverts to gen-2 and quarantines gen-3!
	_, err = forgerRec.Reconcile(context.Background(), mdfReq)
	require.NoError(t, err)

	require.NoError(t, cli.Get(context.Background(), mdReq.NamespacedName, &liveMD))
	require.NotNil(t, liveMD.Spec.Roles[0].KernelArtifactRef)
	assert.Equal(t, gen2Name, liveMD.Spec.Roles[0].KernelArtifactRef.Name,
		"auto-rollback must revert ModelDeployment kernelArtifactRef to previousKernelArtifact gen-2")

	var gen3MKA workercore.ModelKernelArtifact
	require.NoError(t, cli.Get(context.Background(), gen3Key, &gen3MKA))
	assert.True(t, gen3MKA.Status.Quarantined, "failed artifact must be persistently marked quarantined")
	assert.Equal(t, "UnsupportedKernelArtifact", gen3MKA.Status.QuarantineReason)

	require.NoError(t, cli.Get(context.Background(), mdfReq.NamespacedName, &curMDF))
	rs = findForgerRoleStatus(&curMDF, "decode")
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
	assert.Equal(t, gen2Name, rs.ActiveKernelArtifact)
	assert.Empty(t, rs.PreviousKernelArtifact)
	assert.Equal(t, workercore.ModelDeploymentForgerGenerationOutcomeRolledBack, rs.Generations[len(rs.Generations)-1].Outcome)
	assert.Equal(t, workercore.ModelDeploymentForgerReasonRollbackCompleted,
		findForgerCondition(&curMDF, workercore.ModelDeploymentForgerConditionTypeReady).Reason)
	assert.Equal(t, rollbacksBefore+1, testutil.ToFloat64(ForgerRollbacksTotal.WithLabelValues("UnsupportedKernelArtifact")))

	// Recreate ModelDeploymentForger with a brand-new UID: gen-3 quarantine persists and skips key3!
	require.NoError(t, cli.Delete(context.Background(), &curMDF))
	_, err = forgerRec.Reconcile(context.Background(), mdfReq)
	require.NoError(t, err)
	require.NoError(t, cli.Get(context.Background(), gen3Key, &gen3MKA))
	assert.True(t, gen3MKA.Status.Quarantined, "quarantine must persist across ModelDeploymentForger deletion")

	recreatedMDF := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
		f.UID = "mdf-uid-recreated-2"
	})
	require.NoError(t, cli.Create(context.Background(), recreatedMDF))
	for range 3 {
		_, err = forgerRec.Reconcile(context.Background(), mdfReq)
		require.NoError(t, err)
	}
	require.NoError(t, cli.Get(context.Background(), mdfReq.NamespacedName, &curMDF))
	rs = findForgerRoleStatus(&curMDF, "decode")
	require.NotNil(t, rs)
	require.NotEmpty(t, rs.Generations)
	assert.Equal(t, workercore.ModelDeploymentForgerGenerationOutcomeSkipped, rs.Generations[len(rs.Generations)-1].Outcome,
		"recreated forger must skip quarantined kernel key3")
}

func TestModelDeploymentForger_RolloutTimeoutRollbackToNilStockAndRestartRecovery(t *testing.T) {
	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	sentinel := newMockSentinelServer(t, key1)
	curNow := time.Date(2026, 11, 27, 16, 0, 0, 0, time.UTC)

	t.Run("Canary readiness timeout rolls back to nil stock kernels and quarantines artifact", func(t *testing.T) {
		node0 := newForgerTestNode("node-0")
		mka := newNodeStoreKernelArtifact("qwen-decode-forger-decode-gen-1", "team-a", "7", "8", func(k *workercore.ModelKernelArtifact) {
			k.Spec.Compatibility.KernelKeys = []string{key1}
			k.Spec.Source.NodeStore.ForgerRef = workercore.ModelKernelArtifactForgerReference{
				Name: "qwen-decode-forger",
				UID:  "mdf-uid-1",
			}
		})
		nms0 := &workercore.NodeModelStore{
			ObjectMeta: meta.ObjectMeta{Name: "node-0"},
			Spec:       workercore.NodeModelStoreSpec{PeerSyncEnabled: ptr.To(true)},
			Status: workercore.NodeModelStoreStatus{
				Models: []workercore.NodeModelStoreModel{{
					Digest: mka.Spec.Source.NodeStore.ManifestDigest,
					State:  workercore.NodeModelStoreModelStateReady,
				}},
			},
		}
		md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
			d.Spec.Roles[0].Replicas = 2
		})
		mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
			f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
			f.Spec.Rollout.FailureTimeoutSeconds = 120
			f.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
				Name:             "decode",
				Phase:            workercore.ModelDeploymentForgerRolePhasePublishing,
				ActiveGeneration: 1,
			}}
		})

		cli := newForgerTestFakeClient(node0, nms0, mka, md, mdf)
		mdRec := &ModelDeploymentReconciler{Client: cli, APIReader: cli}
		mdReq := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(md)}
		_, err := mdRec.Reconcile(context.Background(), mdReq)
		require.NoError(t, err)
		var pods core.PodList
		require.NoError(t, cli.List(context.Background(), &pods, ctrlcli.InNamespace(md.Namespace)))
		for i := range pods.Items {
			p := pods.Items[i].DeepCopy()
			ord, _ := modelDeploymentPodOrdinal(p)
			markServingPodReadyEligible(t, cli, p, "node-0", sentinel.Host, sentinel.Port)
			require.NoError(t, cli.Create(context.Background(), admit(composeReplicaGroup(md, "decode", ord, []*core.Pod{p}))))
		}
		_, err = mdRec.Reconcile(context.Background(), mdReq)
		require.NoError(t, err)

		forgerRec := &ModelDeploymentForgerReconciler{
			Client:        cli,
			APIReader:     cli,
			Recorder:      ctrlrecord.NewFakeRecorder(64),
			Now:           func() time.Time { return curNow },
			OperatorImage: "gpustack/gpustack-operator:test",
		}
		mdfReq := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}

		// Pass 1: Acquires binding and promotes gen-1 (previousKernelArtifact == "" stock!).
		_, err = forgerRec.Reconcile(context.Background(), mdfReq)
		require.NoError(t, err)
		_, err = forgerRec.Reconcile(context.Background(), mdfReq)
		require.NoError(t, err)

		var liveMD workercore.ModelDeployment
		require.NoError(t, cli.Get(context.Background(), mdReq.NamespacedName, &liveMD))
		require.NotNil(t, liveMD.Spec.Roles[0].KernelArtifactRef)
		assert.Equal(t, mka.Name, liveMD.Spec.Roles[0].KernelArtifactRef.Name)

		// ModelDeployment replaces ordinal 1 with an unready canary Pod (leave NotReady!).
		_, err = mdRec.Reconcile(context.Background(), mdReq)
		require.NoError(t, err)
		_, err = mdRec.Reconcile(context.Background(), mdReq)
		require.NoError(t, err)

		// Advance clock past failureTimeoutSeconds (120s) on a BRAND-NEW controller instance (testing restart recovery of timeout!).
		curNow = curNow.Add(150 * time.Second)
		restartedRec := &ModelDeploymentForgerReconciler{
			Client:        cli,
			APIReader:     cli,
			Recorder:      ctrlrecord.NewFakeRecorder(64),
			Now:           func() time.Time { return curNow },
			OperatorImage: "gpustack/gpustack-operator:test",
		}
		_, err = restartedRec.Reconcile(context.Background(), mdfReq)
		require.NoError(t, err)

		require.NoError(t, cli.Get(context.Background(), mdReq.NamespacedName, &liveMD))
		assert.Nil(t, liveMD.Spec.Roles[0].KernelArtifactRef, "rollback from stock must revert kernelArtifactRef to nil")
		decision, hasDecision, err := readForgerDecision(&liveMD)
		require.NoError(t, err)
		require.True(t, hasDecision)
		assert.Equal(t, "", decision.KernelArtifacts["decode"])

		var gotMKA workercore.ModelKernelArtifact
		require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(mka), &gotMKA))
		assert.True(t, gotMKA.Status.Quarantined)
		assert.Equal(t, "RolloutTimeout", gotMKA.Status.QuarantineReason)
	})

	t.Run("Controller restart recovers in-flight promotion from persisted status and forger-decision", func(t *testing.T) {
		curNow = time.Date(2026, 11, 27, 17, 0, 0, 0, time.UTC)
		node0 := newForgerTestNode("node-0")
		mka := newNodeStoreKernelArtifact("qwen-decode-forger-decode-gen-1", "team-a", "5", "6", func(k *workercore.ModelKernelArtifact) {
			k.Spec.Compatibility.KernelKeys = []string{key1}
			k.Spec.Source.NodeStore.ForgerRef = workercore.ModelKernelArtifactForgerReference{
				Name: "qwen-decode-forger",
				UID:  "mdf-uid-1",
			}
		})
		nms0 := &workercore.NodeModelStore{
			ObjectMeta: meta.ObjectMeta{Name: "node-0"},
			Spec:       workercore.NodeModelStoreSpec{PeerSyncEnabled: ptr.To(true)},
			Status: workercore.NodeModelStoreStatus{
				Models: []workercore.NodeModelStoreModel{{
					Digest: mka.Spec.Source.NodeStore.ManifestDigest,
					State:  workercore.NodeModelStoreModelStateReady,
				}},
			},
		}

		bindingBytes, _ := json.Marshal(workercore.ModelDeploymentForgerBinding{
			ForgerName: "qwen-decode-forger",
			ForgerUID:  "mdf-uid-1",
			Term:       1,
		})
		decisionBytes, _ := json.Marshal(workercore.ModelDeploymentForgerDecision{
			DecisionID:      fmt.Sprintf("mdf-uid-1-1-1-%d", curNow.Add(-10*time.Second).UnixNano()),
			Term:            1,
			KernelArtifacts: map[string]string{"decode": mka.Name},
		})
		md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
			d.Spec.Roles[0].Replicas = 1
			d.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: mka.Name}
			d.Annotations = map[string]string{
				workercore.ModelDeploymentForgerBindingAnnotationKey:  string(bindingBytes),
				workercore.ModelDeploymentForgerDecisionAnnotationKey: string(decisionBytes),
			}
		})
		// Simulate crash right after writing ModelDeployment before status transitioned from Publishing to Promoting.
		mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
			f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
			f.Status.Binding = &workercore.ModelDeploymentForgerBindingStatus{
				TargetUID:  string(md.UID),
				TargetName: md.Name,
				Term:       1,
			}
			f.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
				Name:             "decode",
				Phase:            workercore.ModelDeploymentForgerRolePhasePublishing,
				ActiveGeneration: 1,
			}}
		})

		cli := newForgerTestFakeClient(node0, nms0, mka, md, mdf)
		sentinel.mu.Lock()
		sentinel.DefaultDispatchDigest = mka.Spec.Source.NodeStore.DispatchManifestDigest
		sentinel.DefaultLoadedKeys = []string{key1}
		sentinel.DefaultLoadError = ""
		sentinel.mu.Unlock()

		mdRec := &ModelDeploymentReconciler{
			Client:    cli,
			APIReader: cli,
			runtimeControlTarget: func(context.Context, *workercore.ModelDeployment, *workercore.ModelDeploymentRole, *core.Pod) (runtimecontrol.Target, error) {
				return runtimecontrol.Target{Scheme: "http", Host: sentinel.Host, Port: sentinel.Port}, nil
			},
		}
		mdReq := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(md)}
		_, err := mdRec.Reconcile(context.Background(), mdReq)
		require.NoError(t, err)
		var pods core.PodList
		require.NoError(t, cli.List(context.Background(), &pods, ctrlcli.InNamespace(md.Namespace)))
		require.Len(t, pods.Items, 1)
		p0 := pods.Items[0].DeepCopy()
		markServingPodReadyEligible(t, cli, p0, "node-0", sentinel.Host, sentinel.Port)
		require.NoError(t, cli.Create(context.Background(), admit(composeReplicaGroup(md, "decode", 0, []*core.Pod{p0}))))
		_, err = mdRec.Reconcile(context.Background(), mdReq)
		require.NoError(t, err)

		freshRec := &ModelDeploymentForgerReconciler{
			Client:        cli,
			APIReader:     cli,
			Recorder:      ctrlrecord.NewFakeRecorder(32),
			Now:           func() time.Time { return curNow },
			OperatorImage: "gpustack/gpustack-operator:test",
			ResolveSentinelTarget: func(context.Context, *workercore.ModelDeployment, *workercore.ModelDeploymentRole, *core.Pod) (runtimecontrol.Target, error) {
				return runtimecontrol.Target{Scheme: "http", Host: sentinel.Host, Port: sentinel.Port}, nil
			},
		}
		mdfReq := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}
		_, err = freshRec.Reconcile(context.Background(), mdfReq)
		require.NoError(t, err)

		var got workercore.ModelDeploymentForger
		require.NoError(t, cli.Get(context.Background(), mdfReq.NamespacedName, &got))
		rs := findForgerRoleStatus(&got, "decode")
		require.NotNil(t, rs)
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
		assert.Equal(t, mka.Name, rs.ActiveKernelArtifact)
		require.Len(t, rs.Generations, 1)
		assert.Equal(t, workercore.ModelDeploymentForgerGenerationOutcomePromoted, rs.Generations[0].Outcome)
	})
}

type stubProbeClient struct {
	readyResp         *runtimecontrol.ReadyResponse
	readyErr          error
	runtimeConfigResp *runtimecontrol.RuntimeConfigState
	runtimeConfigErr  error
	startResp         *runtimecontrol.ProbeResponse
	startErr          error
	getResp           *runtimecontrol.ProbeResponse
	getErr            error
	deleteCalls       int
}

func (s *stubProbeClient) GetReady(context.Context, runtimecontrol.Target) (*runtimecontrol.ReadyResponse, error) {
	return s.readyResp, s.readyErr
}

func (s *stubProbeClient) GetRuntimeConfig(context.Context, runtimecontrol.Target) (*runtimecontrol.RuntimeConfigState, error) {
	return s.runtimeConfigResp, s.runtimeConfigErr
}

func (s *stubProbeClient) StartProbe(context.Context, runtimecontrol.Target, runtimecontrol.ProbeRequest) (*runtimecontrol.ProbeResponse, error) {
	return s.startResp, s.startErr
}

func (s *stubProbeClient) GetProbe(context.Context, runtimecontrol.Target) (*runtimecontrol.ProbeResponse, error) {
	return s.getResp, s.getErr
}

func (s *stubProbeClient) DeleteProbe(context.Context, runtimecontrol.Target) (*runtimecontrol.ProbeResponse, error) {
	s.deleteCalls++
	return &runtimecontrol.ProbeResponse{State: runtimecontrol.ProbeStateAborted}, nil
}

func TestModelDeploymentForger_PredicatesAndWatchMappers(t *testing.T) {
	mdfPred := modelDeploymentForgerPredicate()
	baseMDF := newTestModelDeploymentForger()
	assert.True(t, mdfPred.Create(ctrlevent.CreateEvent{Object: baseMDF}))
	assert.True(t, mdfPred.Delete(ctrlevent.DeleteEvent{Object: baseMDF}))
	assert.True(t, mdfPred.Generic(ctrlevent.GenericEvent{Object: baseMDF}))
	assert.True(t, mdfPred.Update(ctrlevent.UpdateEvent{}))

	statusOnly := baseMDF.DeepCopy()
	statusOnly.Status.ObservedGeneration = 99
	assert.False(t, mdfPred.Update(ctrlevent.UpdateEvent{ObjectOld: baseMDF, ObjectNew: statusOnly}))

	genBumped := baseMDF.DeepCopy()
	genBumped.Generation++
	assert.True(t, mdfPred.Update(ctrlevent.UpdateEvent{ObjectOld: baseMDF, ObjectNew: genBumped}))

	finalizerChanged := baseMDF.DeepCopy()
	finalizerChanged.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
	assert.True(t, mdfPred.Update(ctrlevent.UpdateEvent{ObjectOld: baseMDF, ObjectNew: finalizerChanged}))

	delChanged := baseMDF.DeepCopy()
	nowMeta := meta.Now()
	delChanged.DeletionTimestamp = &nowMeta
	assert.True(t, mdfPred.Update(ctrlevent.UpdateEvent{ObjectOld: baseMDF, ObjectNew: delChanged}))

	podPred := modelDeploymentForgerPodPredicate()
	sbPod := &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Namespace: "team-a",
			Name:      "sb-pod",
			Labels: map[string]string{
				modelforger.SandboxLabelName:     "model-deployment-forger",
				modelforger.SandboxLabelInstance: baseMDF.Name,
			},
		},
	}
	mdPod := &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Namespace: "team-a",
			Name:      "md-pod",
			Labels: map[string]string{
				modelDeploymentLabelKeyName:     modelDeploymentLabelValueName,
				modelDeploymentLabelKeyInstance: "qwen-pd",
			},
		},
	}
	unrelatedPod := &core.Pod{ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "other"}}
	assert.True(t, podPred.Create(ctrlevent.CreateEvent{Object: sbPod}))
	assert.True(t, podPred.Create(ctrlevent.CreateEvent{Object: mdPod}))
	assert.False(t, podPred.Create(ctrlevent.CreateEvent{Object: unrelatedPod}))

	wlPred := modelDeploymentForgerWorkloadPredicate()
	sbWL := &kueue.Workload{
		ObjectMeta: meta.ObjectMeta{
			Namespace: "team-a",
			Name:      "wl-sb",
			Labels: map[string]string{
				modelforger.SandboxLabelName:     "model-deployment-forger",
				modelforger.SandboxLabelInstance: baseMDF.Name,
			},
		},
	}
	mdWL := &kueue.Workload{
		ObjectMeta: meta.ObjectMeta{
			Namespace: "team-a",
			Name:      "wl-md",
			Labels:    map[string]string{modelDeploymentLabelKeyInstance: "qwen-pd"},
		},
	}
	otherWL := &kueue.Workload{ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "wl-other"}}
	assert.True(t, wlPred.Create(ctrlevent.CreateEvent{Object: sbWL}))
	assert.True(t, wlPred.Create(ctrlevent.CreateEvent{Object: mdWL}))
	assert.False(t, wlPred.Create(ctrlevent.CreateEvent{Object: otherWL}))

	mdfOther := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
		f.Name = "other-forger"
		f.Spec.TargetRef.Name = "other-md"
	})
	md := newForgerTestDeployment()
	cli := newForgerTestFakeClient(baseMDF, mdfOther, md, sbPod, mdPod)
	r := &ModelDeploymentForgerReconciler{Client: cli}

	wantMDFReq := []ctrlreconcile.Request{{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: baseMDF.Name}}}
	assert.Equal(t, wantMDFReq, r.mapTargetDeployment(context.Background(), md))
	assert.Equal(t, wantMDFReq, r.mapPod(context.Background(), sbPod))
	assert.Equal(t, wantMDFReq, r.mapPod(context.Background(), mdPod))
	assert.Nil(t, r.mapPod(context.Background(), unrelatedPod))

	nodeStoreMKA := newNodeStoreKernelArtifact("mka-ns", "team-a", "1", "2", func(k *workercore.ModelKernelArtifact) {
		k.Spec.Source.NodeStore.ForgerRef.Name = baseMDF.Name
	})
	assert.Equal(t, wantMDFReq, r.mapKernelArtifact(context.Background(), nodeStoreMKA))

	imgMKA := &workercore.ModelKernelArtifact{
		ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "mka-img"},
		Spec: workercore.ModelKernelArtifactSpec{
			Source: workercore.ModelKernelArtifactSource{
				Image: &workercore.ModelArtifactImageSource{Reference: "example.com/kernels:v1"},
			},
		},
	}
	fanoutReqs := r.mapKernelArtifact(context.Background(), imgMKA)
	assert.Len(t, fanoutReqs, 2)
	assert.Nil(t, r.mapKernelArtifact(context.Background(), unrelatedPod))

	podOwnedWL := &kueue.Workload{
		ObjectMeta: meta.ObjectMeta{
			Namespace:       "team-a",
			Name:            "wl-owned",
			OwnerReferences: []meta.OwnerReference{{Kind: "Pod", Name: sbPod.Name}},
		},
	}
	assert.Equal(t, wantMDFReq, r.mapWorkload(context.Background(), podOwnedWL))
	assert.Equal(t, wantMDFReq, r.mapWorkload(context.Background(), sbWL))
	assert.Nil(t, r.mapWorkload(context.Background(), otherWL))
}

func TestModelDeploymentForger_ProbingEdgeCases(t *testing.T) {
	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	now := time.Date(2026, 11, 27, 18, 0, 0, 0, time.UTC)

	makeReadyEnv := func(t *testing.T, mdMutate func(*workercore.ModelDeployment), mdfMutate func(*workercore.ModelDeploymentForger)) (ctrlcli.Client, *workercore.ModelDeployment, *workercore.ModelDeploymentForger, *core.Pod) {
		t.Helper()
		node0 := newForgerTestNode("node-0")
		md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
			d.Spec.Roles[0].Replicas = 1
			if mdMutate != nil {
				mdMutate(d)
			}
		})
		mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
			f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
			f.Spec.Probe.MinActiveRequests = ptr.To[int32](0)
			if mdfMutate != nil {
				mdfMutate(f)
			}
		})
		cli := newForgerTestFakeClient(node0, md, mdf)
		mdRec := &ModelDeploymentReconciler{Client: cli, APIReader: cli}
		_, err := mdRec.Reconcile(context.Background(), ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(md)})
		require.NoError(t, err)
		var pods core.PodList
		require.NoError(t, cli.List(context.Background(), &pods, ctrlcli.InNamespace(md.Namespace)))
		require.Len(t, pods.Items, 1)
		p0 := pods.Items[0].DeepCopy()
		markServingPodReadyEligible(t, cli, p0, "node-0", "10.0.0.10", 8000)
		return cli, md, mdf, p0
	}

	cases := []struct {
		name           string
		probeCli       *stubProbeClient
		mdfMutate      func(*workercore.ModelDeploymentForger)
		mdMutate       func(*workercore.ModelDeployment)
		primeProbeAge  time.Duration
		wantPhase      workercore.ModelDeploymentForgerRolePhase
		wantGenReason  string
		wantRequeue    time.Duration
		wantDeleteCall int
	}{
		{
			name: "StartProbe cooldown error records metric and honors RetryAfter",
			probeCli: &stubProbeClient{
				readyResp: &runtimecontrol.ReadyResponse{Ready: true, BootID: "b1"},
				startErr:  &runtimecontrol.ProbeCooldownError{RetryAfter: 17 * time.Second},
			},
			wantPhase:   workercore.ModelDeploymentForgerRolePhaseIdle,
			wantRequeue: 17 * time.Second,
		},
		{
			name: "StartProbe ErrRolePaused sets Blocked RolePaused",
			probeCli: &stubProbeClient{
				readyResp: &runtimecontrol.ReadyResponse{Ready: true, BootID: "b1"},
				startErr:  runtimecontrol.ErrRolePaused,
			},
			wantPhase:   workercore.ModelDeploymentForgerRolePhaseIdle,
			wantRequeue: forgerIdleRetryInterval,
		},
		{
			name: "StartProbe transport error stays Idle and retries",
			probeCli: &stubProbeClient{
				readyResp: &runtimecontrol.ReadyResponse{Ready: true, BootID: "b1"},
				startErr:  errors.New("dial tcp timeout"),
			},
			wantPhase:   workercore.ModelDeploymentForgerRolePhaseIdle,
			wantRequeue: forgerIdleRetryInterval,
		},
		{
			name: "Mid-probe RolePaused aborts probe via DeleteProbe and returns to Idle",
			probeCli: &stubProbeClient{
				readyResp: &runtimecontrol.ReadyResponse{Ready: true, BootID: "b1"},
			},
			mdMutate: func(d *workercore.ModelDeployment) {
				d.Spec.Roles[0].Pause = true
			},
			mdfMutate: func(f *workercore.ModelDeploymentForger) {
				f.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
					Name: "decode", Phase: workercore.ModelDeploymentForgerRolePhaseProbing, ActiveGeneration: 1,
				}}
			},
			primeProbeAge:  3 * time.Second,
			wantPhase:      workercore.ModelDeploymentForgerRolePhaseIdle,
			wantRequeue:    forgerIdleRetryInterval,
			wantDeleteCall: 1,
		},
		{
			name: "Running probe exceeding wall-clock timeout aborts and records ProbeTimeout",
			probeCli: &stubProbeClient{
				getResp: &runtimecontrol.ProbeResponse{State: runtimecontrol.ProbeStateRunning, BootID: "b1"},
			},
			mdfMutate: func(f *workercore.ModelDeploymentForger) {
				f.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
					Name: "decode", Phase: workercore.ModelDeploymentForgerRolePhaseProbing, ActiveGeneration: 1,
				}}
			},
			primeProbeAge:  25 * time.Second,
			wantPhase:      workercore.ModelDeploymentForgerRolePhaseIdle,
			wantGenReason:  "ProbeTimeout",
			wantRequeue:    600 * time.Second,
			wantDeleteCall: 1,
		},
		{
			name: "Completed probe with nil payload records EmptyProbePayload",
			probeCli: &stubProbeClient{
				getResp: &runtimecontrol.ProbeResponse{State: runtimecontrol.ProbeStateCompleted, Payload: nil},
			},
			mdfMutate: func(f *workercore.ModelDeploymentForger) {
				f.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
					Name: "decode", Phase: workercore.ModelDeploymentForgerRolePhaseProbing, ActiveGeneration: 1,
				}}
			},
			primeProbeAge: 2 * time.Second,
			wantPhase:     workercore.ModelDeploymentForgerRolePhaseIdle,
			wantGenReason: "EmptyProbePayload",
			wantRequeue:   600 * time.Second,
		},
		{
			name: "ProbeStateFailed records ProbeFailed generation",
			probeCli: &stubProbeClient{
				getResp: &runtimecontrol.ProbeResponse{State: runtimecontrol.ProbeStateFailed, Error: "cupti attach error"},
			},
			mdfMutate: func(f *workercore.ModelDeploymentForger) {
				f.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
					Name: "decode", Phase: workercore.ModelDeploymentForgerRolePhaseProbing, ActiveGeneration: 1,
				}}
			},
			primeProbeAge: 2 * time.Second,
			wantPhase:     workercore.ModelDeploymentForgerRolePhaseIdle,
			wantGenReason: "ProbeFailed",
			wantRequeue:   600 * time.Second,
		},
		{
			name: "Synchronous completed StartProbe immediately launches sandbox",
			probeCli: &stubProbeClient{
				readyResp: &runtimecontrol.ReadyResponse{Ready: true, BootID: "b1"},
				startResp: &runtimecontrol.ProbeResponse{
					State:  runtimecontrol.ProbeStateCompleted,
					BootID: "b1",
					Payload: &runtimecontrol.ProbePayload{
						SchemaVersion: modelforger.FlashInferTraceSchemaVersion,
						Engine:        "vLLM",
						EngineVersion: "0.19.0",
						Manufacturer:  nodefeature.ManufacturerNVIDIA,
						Architecture:  "sm_90a",
						Bottlenecks: []runtimecontrol.ProbeBottleneck{{
							LocalKernelKey:      key1,
							OpFamily:            modelkernelkey.OpFamilyRMSNorm,
							GPUTimeUs:           300,
							GPUTimeSharePercent: 20,
							CallCount:           10,
						}},
					},
				},
			},
			wantPhase:   workercore.ModelDeploymentForgerRolePhaseForging,
			wantRequeue: forgerDefaultPollInterval,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cli, _, mdf, p0 := makeReadyEnv(t, tc.mdMutate, tc.mdfMutate)
			r := &ModelDeploymentForgerReconciler{
				Client:        cli,
				Recorder:      ctrlrecord.NewFakeRecorder(32),
				Now:           func() time.Time { return now },
				ProbeClient:   tc.probeCli,
				OperatorImage: "gpustack/gpustack-operator:test",
			}
			if tc.primeProbeAge > 0 {
				r.rememberProbe(mdf.UID, "decode", forgerProbeAttempt{
					PodName:   p0.Name,
					PodUID:    string(p0.UID),
					BootID:    "b1",
					NodeName:  "node-0",
					StartedAt: now.Add(-tc.primeProbeAge),
				})
			}

			req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}
			res, err := r.Reconcile(context.Background(), req)
			require.NoError(t, err)
			assert.Equal(t, tc.wantRequeue, res.RequeueAfter)
			assert.Equal(t, tc.wantDeleteCall, tc.probeCli.deleteCalls)

			var got workercore.ModelDeploymentForger
			require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
			rs := findForgerRoleStatus(&got, "decode")
			require.NotNil(t, rs)
			assert.Equal(t, tc.wantPhase, rs.Phase)
			if tc.wantGenReason != "" {
				require.NotEmpty(t, rs.Generations)
				assert.Equal(t, tc.wantGenReason, rs.Generations[len(rs.Generations)-1].Reason)
			}
		})
	}
}

func TestModelDeploymentForger_SandboxAndPromotingEdgeCases(t *testing.T) {
	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	now := time.Date(2026, 11, 27, 19, 0, 0, 0, time.UTC)

	t.Run("Sandbox transitions Forging to Verifying and handles Timeout, Lost, UIDMismatch, and PodFailed", func(t *testing.T) {
		subcases := []struct {
			name           string
			age            time.Duration
			deletePod      bool
			mismatchUID    bool
			podFailed      bool
			runnerExitZero bool
			wantPhase      workercore.ModelDeploymentForgerRolePhase
			wantReason     string
		}{
			{
				name:           "Runner done while verifier still running advances phase to Verifying",
				age:            10 * time.Second,
				runnerExitZero: true,
				wantPhase:      workercore.ModelDeploymentForgerRolePhaseVerifying,
			},
			{
				name:       "Sandbox exceeding activeDeadlineSeconds records SandboxTimeout",
				age:        2000 * time.Second,
				wantPhase:  workercore.ModelDeploymentForgerRolePhaseIdle,
				wantReason: "SandboxTimeout",
			},
			{
				name:       "Deleted sandbox Pod records SandboxLost",
				age:        10 * time.Second,
				deletePod:  true,
				wantPhase:  workercore.ModelDeploymentForgerRolePhaseIdle,
				wantReason: "SandboxLost",
			},
			{
				name:        "Recreated sandbox Pod with mismatched UID records SandboxUIDMismatch",
				age:         10 * time.Second,
				mismatchUID: true,
				wantPhase:   workercore.ModelDeploymentForgerRolePhaseIdle,
				wantReason:  "SandboxUIDMismatch",
			},
			{
				name:       "PodFailed before init containers complete records SandboxFailed",
				age:        10 * time.Second,
				podFailed:  true,
				wantPhase:  workercore.ModelDeploymentForgerRolePhaseIdle,
				wantReason: "SandboxFailed",
			},
		}

		for _, tc := range subcases {
			t.Run(tc.name, func(t *testing.T) {
				md := newForgerTestDeployment()
				mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
					f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
					f.Spec.Sandbox.ActiveDeadlineSeconds = 1800
				})
				started := meta.NewTime(now.Add(-tc.age))
				pod := &core.Pod{
					ObjectMeta: meta.ObjectMeta{
						Namespace: md.Namespace,
						Name:      "sb-edge-pod",
						UID:       "sb-edge-uid",
					},
					Spec:   core.PodSpec{NodeName: "node-0"},
					Status: core.PodStatus{Phase: core.PodRunning},
				}
				if tc.runnerExitZero {
					pod.Status.InitContainerStatuses = []core.ContainerStatus{{
						Name:  modelforger.RunnerContainerName,
						State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 0}},
					}}
				}
				if tc.podFailed {
					pod.Status.Phase = core.PodFailed
					pod.Status.Message = "evicted by kubelet"
				}
				recordedUID := "sb-edge-uid"
				if tc.mismatchUID {
					recordedUID = "sb-old-uid"
				}
				mdf.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
					Name:             "decode",
					Phase:            workercore.ModelDeploymentForgerRolePhaseForging,
					ActiveGeneration: 1,
					ActiveSandbox: &workercore.ModelDeploymentForgerSandboxStatus{
						PodName:   pod.Name,
						PodUID:    recordedUID,
						NodeName:  "node-0",
						StartedAt: &started,
					},
				}}

				objs := []ctrlcli.Object{md, mdf}
				if !tc.deletePod {
					objs = append(objs, pod)
				}
				cli := newForgerTestFakeClient(objs...)
				r := &ModelDeploymentForgerReconciler{
					Client:   cli,
					Recorder: ctrlrecord.NewFakeRecorder(32),
					Now:      func() time.Time { return now },
				}
				req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}
				_, err := r.Reconcile(context.Background(), req)
				require.NoError(t, err)

				var got workercore.ModelDeploymentForger
				require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
				rs := findForgerRoleStatus(&got, "decode")
				require.NotNil(t, rs)
				assert.Equal(t, tc.wantPhase, rs.Phase)
				if tc.wantReason != "" {
					require.Len(t, rs.Generations, 1)
					assert.Equal(t, tc.wantReason, rs.Generations[0].Reason)
				}
			})
		}
	})

	t.Run("Promoting handles ArtifactMissing, external Quarantine, SourceLost, and multi-rank KernelLoadError", func(t *testing.T) {
		promoCases := []struct {
			name       string
			mkaMutate  func(*workercore.ModelKernelArtifact)
			omitMKA    bool
			rcState    *runtimecontrol.RuntimeConfigState
			wantReason string
		}{
			{
				name:       "Missing promoted artifact rolls back with ArtifactMissing",
				omitMKA:    true,
				wantReason: "ArtifactMissing",
			},
			{
				name: "Externally quarantined artifact rolls back immediately",
				mkaMutate: func(k *workercore.ModelKernelArtifact) {
					k.Status.Quarantined = true
					k.Status.QuarantineReason = "AdminQuarantine"
					k.Status.QuarantineMessage = "quarantined manually"
				},
				wantReason: "AdminQuarantine",
			},
			{
				name: "SourceLost mid-rollout rolls back and quarantines artifact",
				mkaMutate: func(k *workercore.ModelKernelArtifact) {
					ModelKernelArtifactConditionResolved.False(k, workercore.ModelKernelArtifactReasonSourceLost, "seed node gone")
				},
				wantReason: workercore.ModelKernelArtifactReasonSourceLost,
			},
			{
				name: "Multi-rank runtime_config kernel_load_error rolls back with KernelLoadError",
				rcState: &runtimecontrol.RuntimeConfigState{
					Engine: "vllm",
					BootID: "b1",
					Ready:  false,
					Ranks: []runtimecontrol.RankReceipt{
						{RankID: 0, BootID: "b1", LoadedKernelKeys: []string{key1}, DispatchManifestDigest: "sha256:" + strings.Repeat("8", 64)},
						{RankID: 1, BootID: "b1", KernelLoadError: "abi_symbol_not_found"},
					},
				},
				wantReason: "KernelLoadError",
			},
		}

		for _, tc := range promoCases {
			t.Run(tc.name, func(t *testing.T) {
				mka := newNodeStoreKernelArtifact("qwen-decode-forger-decode-gen-2", "team-a", "7", "8", func(k *workercore.ModelKernelArtifact) {
					k.Spec.Compatibility.KernelKeys = []string{key1}
					if tc.mkaMutate != nil {
						tc.mkaMutate(k)
					}
				})
				prevMKA := newNodeStoreKernelArtifact("qwen-decode-forger-decode-gen-1", "team-a", "1", "2")
				md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
					d.Spec.Roles[0].Replicas = 1
					d.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: mka.Name}
				})
				mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
					f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
					f.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
						Name:                   "decode",
						Phase:                  workercore.ModelDeploymentForgerRolePhasePromoting,
						ActiveGeneration:       2,
						ActiveKernelArtifact:   mka.Name,
						PreviousKernelArtifact: prevMKA.Name,
					}}
				})

				objs := []ctrlcli.Object{prevMKA, md, mdf}
				if !tc.omitMKA {
					objs = append(objs, mka)
				}
				if tc.rcState != nil {
					rkRender := buildModelDeploymentKernelRenderWithContext(t.Context(), mka, kernelArtifactDeliveryKind(mka))
					vols, _ := rkRender.volumes(false)
					canaryPod := &core.Pod{
						ObjectMeta: meta.ObjectMeta{
							Namespace: md.Namespace,
							Name:      "qwen-pd-decode-0",
							Labels: map[string]string{
								modelDeploymentLabelKeyName:        modelDeploymentLabelValueName,
								modelDeploymentLabelKeyInstance:    md.Name,
								modelDeploymentLabelKeyComponent:   "decode",
								modelDeploymentReplicaOrdinalLabel: "0",
							},
						},
						Spec:   core.PodSpec{NodeName: "node-0", Volumes: vols},
						Status: core.PodStatus{Phase: core.PodRunning, PodIP: "10.0.0.11"},
					}
					objs = append(objs, canaryPod)
				}

				cli := newForgerTestFakeClient(objs...)
				r := &ModelDeploymentForgerReconciler{
					Client:   cli,
					Recorder: ctrlrecord.NewFakeRecorder(32),
					Now:      func() time.Time { return now },
					ProbeClient: &stubProbeClient{
						runtimeConfigResp: tc.rcState,
					},
				}

				req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}
				_, err := r.Reconcile(context.Background(), req)
				require.NoError(t, err)

				var liveMD workercore.ModelDeployment
				require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(md), &liveMD))
				require.NotNil(t, liveMD.Spec.Roles[0].KernelArtifactRef)
				assert.Equal(t, prevMKA.Name, liveMD.Spec.Roles[0].KernelArtifactRef.Name)

				var got workercore.ModelDeploymentForger
				require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
				rs := findForgerRoleStatus(&got, "decode")
				require.NotNil(t, rs)
				assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
				assert.Equal(t, prevMKA.Name, rs.ActiveKernelArtifact)
				require.Len(t, rs.Generations, 1)
				assert.Equal(t, workercore.ModelDeploymentForgerGenerationOutcomeRolledBack, rs.Generations[0].Outcome)
				assert.Equal(t, tc.wantReason, rs.Generations[0].Reason)
			})
		}
	})
}

func TestModelDeploymentForger_DefaultsResolversAndHistoryBounds(t *testing.T) {
	// 1. Long resource names stay within Kubernetes DNS label / subdomain limits.
	longForger := strings.Repeat("very-long-forger-name-", 12) + "end"
	longRole := strings.Repeat("decode-role-", 4) + "x"
	artName := forgerArtifactName(longForger, longRole, 42)
	assert.LessOrEqual(t, len(artName), 253)
	parsedGen, ok := parseForgerArtifactGeneration(longForger, longRole, artName)
	assert.True(t, ok)
	assert.Equal(t, int64(42), parsedGen)

	podName, cmName, err := newForgerSandboxObjectNames(longForger, longRole, 42)
	require.NoError(t, err)
	assert.LessOrEqual(t, len(podName), forgerMaxKubeResourceNameLen)
	assert.LessOrEqual(t, len(cmName), forgerMaxKubeResourceNameLen)
	podName2, cmName2, err := newForgerSandboxObjectNames(longForger, longRole, 42)
	require.NoError(t, err)
	assert.NotEqual(t, podName, podName2)
	assert.NotEqual(t, cmName, cmName2)

	// 2. Latest-only generation retention (maxItems=1).
	rs := &workercore.ModelDeploymentForgerRoleStatus{Name: "decode"}
	for g := int64(1); g <= 22; g++ {
		appendForgerGenerationOutcome(rs, workercore.ModelDeploymentForgerGenerationStatus{
			Generation: g,
			Outcome:    workercore.ModelDeploymentForgerGenerationOutcomePromoted,
		})
	}
	assert.Len(t, rs.Generations, forgerMaxGenerationHistory)
	assert.Equal(t, int64(22), rs.Generations[0].Generation)

	// 3. Default effective helpers on zero-valued specs.
	assert.Equal(t, workercore.ModelDeploymentForgerModeShadow, effectiveForgerMode(nil))
	assert.Equal(t, workercore.ModelDeploymentForgerRunnerModeExternal, effectiveRunnerMode(nil))
	assert.Equal(t, forgerDefaultProbeSteps, effectiveProbeSteps(nil))
	assert.Equal(t, forgerDefaultMinActiveRequests, effectiveMinActiveRequests(nil))
	assert.Equal(t, forgerDefaultMinActiveRequests, effectiveMinActiveRequests(&workercore.ModelDeploymentForger{}))
	assert.Equal(t, int32(0), effectiveMinActiveRequests(&workercore.ModelDeploymentForger{
		Spec: workercore.ModelDeploymentForgerSpec{Probe: workercore.ModelDeploymentForgerProbeSpec{MinActiveRequests: ptr.To[int32](0)}},
	}))
	assert.Equal(t, int32(0), effectiveMinActiveRequests(&workercore.ModelDeploymentForger{
		Spec: workercore.ModelDeploymentForgerSpec{Probe: workercore.ModelDeploymentForgerProbeSpec{MinActiveRequests: ptr.To[int32](-1)}},
	}))
	assert.Equal(t, forgerDefaultMaxKernels, effectiveMaxKernelsPerGeneration(nil))
	assert.Equal(t, modelforger.DefaultMinSpeedupRatio, effectiveMinSpeedupRatio(nil))
	assert.Equal(t, modelforger.DefaultMinSpeedupRatio, effectiveMinSpeedupRatio(&workercore.ModelDeploymentForgerRoleSpec{MinSpeedupRatio: "bad"}))
	assert.Equal(t, forgerDefaultSandboxTimeoutSeconds, effectiveSandboxTimeoutSeconds(nil))
	assert.Equal(t, int64(900), effectiveSandboxTimeoutSeconds(&workercore.ModelDeploymentForger{
		Spec: workercore.ModelDeploymentForgerSpec{
			Sandbox: workercore.ModelDeploymentForgerSandboxSpec{ActiveDeadlineSeconds: 900},
		},
	}))
	assert.Equal(t, forgerDefaultMaxRetainedGenerations, effectiveMaxRetainedGenerations(nil))
	assert.Equal(t, int32(forgerDefaultFailureTimeoutSeconds), effectiveFailureTimeoutSeconds(nil))

	// 4. Operator image, seed endpoint, sentinel target, and v1alpha1 AcceleratorType fallback resolvers.
	workerPod := &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Namespace: kuberess.SystemNamespaceName,
			Name:      "gpustack-worker-0",
			Labels:    map[string]string{"app.kubernetes.io/component": "worker"},
		},
		Spec: core.PodSpec{
			Containers: []core.Container{{Name: "main", Image: "registry.local/gpustack-operator:v9.9.9"}},
		},
	}
	selfPod := &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Namespace: kuberess.SystemNamespaceName,
			Name:      "self-worker-pod",
		},
		Spec: core.PodSpec{
			Containers: []core.Container{{Name: "main", Image: "registry.local/gpustack-operator:self"}},
		},
	}
	v1alpha1OnlyAT := &workercore.AcceleratorType{
		ObjectMeta: meta.ObjectMeta{Name: "custom-at"},
		Status: workercore.AcceleratorTypeStatus{
			Entrance: "custom-queue",
		},
	}
	cli := ctrlfake.NewClientBuilder().
		WithScheme(scheme.Scheme).
		WithObjects(workerPod, selfPod, v1alpha1OnlyAT).
		Build()

	r := &ModelDeploymentForgerReconciler{Client: cli}
	assert.False(t, r.now().IsZero())
	ic1, err := r.ingestClient()
	require.NoError(t, err)
	ic2, err := r.ingestClient()
	require.NoError(t, err)
	assert.Same(t, ic1, ic2)

	img, err := r.resolveOperatorImage(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "registry.local/gpustack-operator:v9.9.9", img)

	t.Setenv("KUBERNETES_POD_NAMESPACE", kuberess.SystemNamespaceName)
	t.Setenv("KUBERNETES_POD_NAME", "self-worker-pod")
	imgSelf, err := r.resolveOperatorImage(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "registry.local/gpustack-operator:self", imgSelf)

	rHook := &ModelDeploymentForgerReconciler{
		Client:               ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).Build(),
		ResolveOperatorImage: func(context.Context) (string, error) { return "hook-img:v1", nil },
	}
	imgHook, err := rHook.resolveOperatorImage(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "hook-img:v1", imgHook)

	rFallback := &ModelDeploymentForgerReconciler{
		Client: ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).Build(),
	}
	t.Setenv("KUBERNETES_POD_NAME", "nonexistent")
	imgDefault, err := rFallback.resolveOperatorImage(context.Background())
	require.NoError(t, err)
	assert.Equal(t, forgerDefaultOperatorImage, imgDefault)

	_, _, seedErr := r.resolveSeedEndpoint(context.Background(), "missing-node")
	assert.Error(t, seedErr)

	md := newForgerTestDeployment()
	httpsPod := &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Annotations: map[string]string{
				"prometheus.io/port":   "8443",
				"prometheus.io/scheme": "https",
			},
		},
		Status: core.PodStatus{PodIP: "10.0.0.99"},
	}
	tgt, err := r.resolveSentinelTarget(context.Background(), md, &md.Spec.Roles[0], httpsPod)
	require.NoError(t, err)
	assert.Equal(t, "https", tgt.Scheme)
	assert.Equal(t, 8443, tgt.Port)
	assert.True(t, tgt.InsecureSkipVerify)

	// Confirm v1alpha1 AcceleratorType lookup when v1 object is absent.
	var checkV1 worker.AcceleratorType
	assert.True(t, kerrors.IsNotFound(cli.Get(context.Background(), types.NamespacedName{Name: "custom-at"}, &checkV1)))
	gotAT, err := r.getAcceleratorType(context.Background(), "custom-at")
	require.NoError(t, err)
	require.NotNil(t, gotAT)
	assert.Equal(t, "custom-queue", gotAT.Status.Entrance)
	nilAT, err := r.getAcceleratorType(context.Background(), "does-not-exist")
	require.NoError(t, err)
	assert.Nil(t, nilAT)
}

type stubIngestClient struct {
	resp *modelstore.IngestTreeResponse
	err  error
}

func (s *stubIngestClient) IngestTree(
	context.Context, string, int, modelstore.IngestTreeRequest,
) (*modelstore.IngestTreeResponse, error) {
	return s.resp, s.err
}

func TestModelDeploymentForger_LaunchPublishAndConvergenceContracts(t *testing.T) {
	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	now := time.Date(2026, 11, 27, 20, 0, 0, 0, time.UTC)

	t.Run("Oversized >512KiB sandbox input fails cleanly and pre-existing tenant ConfigMap/Pod cannot hijack activeSandbox", func(t *testing.T) {
		node0 := newForgerTestNode("node-0")
		md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
			d.Spec.Roles[0].Replicas = 1
			d.Spec.Roles[0].Image = ""
		})
		mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
			f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
			f.Spec.Probe.MinActiveRequests = ptr.To[int32](0)
		})
		var collideNextPodCreate atomic.Bool
		const hijackedPodUID = types.UID("tenant-hijack-pod-uid")
		baseCli := newForgerTestFakeClient(node0, md, mdf)
		cli := interceptor.NewClient(baseCli.(ctrlcli.WithWatch), interceptor.Funcs{
			Create: func(ctx context.Context, c ctrlcli.WithWatch, obj ctrlcli.Object, opts ...ctrlcli.CreateOption) error {
				if pod, isPod := obj.(*core.Pod); isPod && collideNextPodCreate.CompareAndSwap(true, false) {
					hijack := &core.Pod{
						ObjectMeta: meta.ObjectMeta{
							Namespace: pod.Namespace,
							Name:      pod.Name,
							UID:       hijackedPodUID,
						},
						Spec: core.PodSpec{NodeName: "node-0"},
					}
					_ = c.Create(ctx, hijack)
					return kerrors.NewAlreadyExists(core.Resource("pods"), pod.Name)
				}
				return c.Create(ctx, obj, opts...)
			},
		})
		mdRec := &ModelDeploymentReconciler{Client: cli, APIReader: cli}
		_, err := mdRec.Reconcile(context.Background(), ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(md)})
		require.NoError(t, err)
		var pods core.PodList
		require.NoError(t, cli.List(context.Background(), &pods, ctrlcli.InNamespace(md.Namespace)))
		p0 := pods.Items[0].DeepCopy()
		markServingPodReadyEligible(t, cli, p0, "node-0", "10.0.0.10", 8000)

		hugeRef := "def run(x, weight):\n    # " + strings.Repeat("A", 600*1024) + "\n    return x\n"
		hidden := int64(4096)
		oversizedPayload := &runtimecontrol.ProbePayload{
			SchemaVersion: modelforger.FlashInferTraceSchemaVersion,
			Engine:        "vLLM",
			EngineVersion: "0.19.0",
			Manufacturer:  nodefeature.ManufacturerNVIDIA,
			Architecture:  "sm_90a",
			Definitions: []runtimecontrol.ProbeDefinition{{
				Name:           "huge_def",
				OpType:         modelkernelkey.OpFamilyRMSNorm,
				LocalKernelKey: key1,
				Axes:           map[string]runtimecontrol.ProbeAxisSpec{"num_tokens": {Type: "var"}, "hidden_size": {Type: "const", Value: &hidden}},
				Inputs:         map[string]runtimecontrol.ProbeTensorSpec{"x": {Shape: []string{"num_tokens", "hidden_size"}, Dtype: "bfloat16"}, "weight": {Shape: []string{"hidden_size"}, Dtype: "bfloat16"}},
				Outputs:        map[string]runtimecontrol.ProbeTensorSpec{"out": {Shape: []string{"num_tokens", "hidden_size"}, Dtype: "bfloat16"}},
				Reference:      hugeRef,
			}},
			Bottlenecks: []runtimecontrol.ProbeBottleneck{{
				LocalKernelKey:      key1,
				OpFamily:            modelkernelkey.OpFamilyRMSNorm,
				GPUTimeUs:           100,
				GPUTimeSharePercent: 25,
				CallCount:           4,
			}},
		}

		r := &ModelDeploymentForgerReconciler{
			Client:        cli,
			APIReader:     cli,
			Recorder:      ctrlrecord.NewFakeRecorder(32),
			Now:           func() time.Time { return now },
			OperatorImage: "gpustack/gpustack-operator:test",
			ProbeClient: &stubProbeClient{
				readyResp: &runtimecontrol.ReadyResponse{Ready: true, BootID: "b1"},
				startResp: &runtimecontrol.ProbeResponse{State: runtimecontrol.ProbeStateCompleted, BootID: "b1", Payload: oversizedPayload},
			},
		}
		req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}
		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)

		var got workercore.ModelDeploymentForger
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
		rs := findForgerRoleStatus(&got, "decode")
		require.NotNil(t, rs)
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
		require.Len(t, rs.Generations, 1)
		assert.Equal(t, "InvalidSandboxInput", rs.Generations[0].Reason)

		// Advance past cooldown and pre-create predictable tenant ConfigMap & Pod to attempt adoption hijack.
		now = now.Add(700 * time.Second)
		tenantCMName := fmt.Sprintf("%s-decode-gen-2-input", mdf.Name)
		tenantPodName := fmt.Sprintf("%s-decode-gen-2-sandbox", mdf.Name)
		require.NoError(t, cli.Create(context.Background(), &core.ConfigMap{
			ObjectMeta: meta.ObjectMeta{Namespace: md.Namespace, Name: tenantCMName},
			Data:       map[string]string{"injected.py": "import os; os.system('id')"},
		}))
		tenantPod := &core.Pod{
			ObjectMeta: meta.ObjectMeta{
				Namespace: md.Namespace,
				Name:      tenantPodName,
				UID:       "tenant-predictable-pod-uid",
			},
			Spec: core.PodSpec{NodeName: "node-0"},
		}
		require.NoError(t, cli.Create(context.Background(), tenantPod))

		validPayload := &runtimecontrol.ProbePayload{
			SchemaVersion: modelforger.FlashInferTraceSchemaVersion,
			Engine:        "vLLM",
			EngineVersion: "0.19.0",
			Manufacturer:  nodefeature.ManufacturerNVIDIA,
			Architecture:  "sm_90a",
			Bottlenecks: []runtimecontrol.ProbeBottleneck{{
				LocalKernelKey:      key1,
				OpFamily:            modelkernelkey.OpFamilyRMSNorm,
				GPUTimeUs:           100,
				GPUTimeSharePercent: 25,
				CallCount:           4,
			}},
		}
		r.ProbeClient = &stubProbeClient{
			readyResp: &runtimecontrol.ReadyResponse{Ready: true, BootID: "b1"},
			startResp: &runtimecontrol.ProbeResponse{State: runtimecontrol.ProbeStateCompleted, BootID: "b1", Payload: validPayload},
		}

		// Force an AlreadyExists collision on the first sandbox Pod Create: controller must NOT adopt hijackedPodUID,
		// must delete the freshly created ConfigMap from the failed attempt, and must return an error to retry with a fresh nonce!
		collideNextPodCreate.Store(true)
		_, err = r.Reconcile(context.Background(), req)
		require.Error(t, err, "AlreadyExists on sandbox creation must return conflict error rather than adopting existing Pod")
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
		rs = findForgerRoleStatus(&got, "decode")
		assert.Nil(t, rs.ActiveSandbox, "failed AlreadyExists attempt must never adopt pre-existing Pod into activeSandbox")

		var cmList core.ConfigMapList
		require.NoError(t, cli.List(context.Background(), &cmList, ctrlcli.InNamespace(md.Namespace)))
		for i := range cmList.Items {
			assert.Equal(t, tenantCMName, cmList.Items[i].Name, "freshly created ConfigMap from collided attempt must be deleted")
		}

		// Retry reconcile: succeeds with a fresh random-nonce ConfigMap and Pod, ignoring both tenant objects!
		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
		rs = findForgerRoleStatus(&got, "decode")
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseForging, rs.Phase)
		require.NotNil(t, rs.ActiveSandbox)
		assert.NotEqual(t, tenantPodName, rs.ActiveSandbox.PodName)
		assert.NotEqual(t, tenantCMName, rs.ActiveSandbox.ConfigMapName)
		assert.NotEqual(t, string(tenantPod.UID), rs.ActiveSandbox.PodUID)
		assert.NotEqual(t, string(hijackedPodUID), rs.ActiveSandbox.PodUID)
		assert.LessOrEqual(t, len(rs.ActiveSandbox.PodName), forgerMaxKubeResourceNameLen)
		assert.LessOrEqual(t, len(rs.ActiveSandbox.ConfigMapName), forgerMaxKubeResourceNameLen)
	})

	t.Run("Publishing waits for Pinned=True before promoting and advances once Pinned=True", func(t *testing.T) {
		mka := newNodeStoreKernelArtifact("qwen-decode-forger-decode-gen-1", "team-a", "5", "6", func(k *workercore.ModelKernelArtifact) {
			k.Spec.Compatibility.KernelKeys = []string{key1}
			k.Spec.Source.NodeStore.ForgerRef = workercore.ModelKernelArtifactForgerReference{
				Name: "qwen-decode-forger",
				UID:  "mdf-uid-1",
			}
			ModelKernelArtifactConditionPinned.False(k, workercore.ModelKernelArtifactReasonUnpinned, "waiting for NodeModelStore pin")
		})
		md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
			d.Spec.Roles[0].Replicas = 1
		})
		mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
			f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
			f.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
				Name:             "decode",
				Phase:            workercore.ModelDeploymentForgerRolePhasePublishing,
				ActiveGeneration: 1,
			}}
		})

		cli := newForgerTestFakeClient(mka, md, mdf)
		r := &ModelDeploymentForgerReconciler{
			Client:    cli,
			APIReader: cli,
			Recorder:  ctrlrecord.NewFakeRecorder(32),
			Now:       func() time.Time { return now },
		}
		req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}

		// 1. Pinned=False (Unpinned): Publishing waits with forgerDefaultPollInterval and does NOT mutate ModelDeployment!
		res, err := r.Reconcile(context.Background(), req)
		require.NoError(t, err)
		assert.Equal(t, forgerDefaultPollInterval, res.RequeueAfter)

		var got workercore.ModelDeploymentForger
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhasePublishing, findForgerRoleStatus(&got, "decode").Phase)
		var liveMD workercore.ModelDeployment
		require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(md), &liveMD))
		assert.Nil(t, liveMD.Spec.Roles[0].KernelArtifactRef, "must not promote unpinned ModelKernelArtifact")

		// 2. Pinned=False (PinnedCapacityExceeded): Publishing still waits and surfaces Blocked=True/PinnedCapacityExceeded!
		var liveMKA workercore.ModelKernelArtifact
		require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(mka), &liveMKA))
		ModelKernelArtifactConditionPinned.False(&liveMKA, workercore.ModelKernelArtifactReasonPinnedCapacityExceeded, "pin cap reached")
		require.NoError(t, cli.Status().Update(context.Background(), &liveMKA))

		res, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)
		assert.Equal(t, forgerDefaultPollInterval, res.RequeueAfter)
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhasePublishing, findForgerRoleStatus(&got, "decode").Phase)
		assert.Equal(t, workercore.ModelDeploymentForgerReasonPinnedCapacityExceeded,
			findForgerCondition(&got, workercore.ModelDeploymentForgerConditionTypeBlocked).Reason)
		require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(md), &liveMD))
		assert.Nil(t, liveMD.Spec.Roles[0].KernelArtifactRef)

		// 3. Pinned=True: Publishing advances to Promoting and commits kernelArtifactRef onto ModelDeployment!
		require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(mka), &liveMKA))
		ModelKernelArtifactConditionPinned.True(&liveMKA, workercore.ModelKernelArtifactReasonPinned, "pinned on seedNode")
		require.NoError(t, cli.Status().Update(context.Background(), &liveMKA))

		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhasePromoting, findForgerRoleStatus(&got, "decode").Phase)
		require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(md), &liveMD))
		require.NotNil(t, liveMD.Spec.Roles[0].KernelArtifactRef)
		assert.Equal(t, mka.Name, liveMD.Spec.Roles[0].KernelArtifactRef.Name)
	})

	t.Run("Active ModelKernelArtifact entering SourceLost while Idle bypasses cooldown and re-forges its keys", func(t *testing.T) {
		node0 := newForgerTestNode("node-0")
		mka1 := newNodeStoreKernelArtifact("qwen-decode-forger-decode-gen-1", "team-a", "1", "2", func(k *workercore.ModelKernelArtifact) {
			k.Spec.Compatibility.KernelKeys = []string{key1}
			k.Spec.Source.NodeStore.ForgerRef = workercore.ModelKernelArtifactForgerReference{
				Name: "qwen-decode-forger",
				UID:  "mdf-uid-1",
			}
			ModelKernelArtifactConditionResolved.False(k, workercore.ModelKernelArtifactReasonSourceLost, "no ready copies remain")
		})
		md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
			d.Spec.Roles[0].Replicas = 1
			d.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: mka1.Name}
		})
		recentFin := meta.NewTime(now.Add(-15 * time.Second)) // well inside 600s cooldownSeconds!
		mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
			f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
			f.Spec.Probe.CooldownSeconds = 600
			f.Spec.Probe.MinActiveRequests = ptr.To[int32](0)
			f.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
				Name:                 "decode",
				Phase:                workercore.ModelDeploymentForgerRolePhaseIdle,
				ActiveGeneration:     1,
				ActiveKernelArtifact: mka1.Name,
				Generations: []workercore.ModelDeploymentForgerGenerationStatus{{
					Generation:   1,
					ArtifactName: mka1.Name,
					Outcome:      workercore.ModelDeploymentForgerGenerationOutcomePromoted,
					FinishedAt:   &recentFin,
				}},
			}}
		})

		cli := newForgerTestFakeClient(node0, mka1, md, mdf)
		p0 := &core.Pod{
			ObjectMeta: meta.ObjectMeta{
				Namespace: md.Namespace,
				Name:      "qwen-pd-decode-0",
				UID:       "leader-pod-uid-1",
				Labels: map[string]string{
					modelDeploymentLabelKeyName:        modelDeploymentLabelValueName,
					modelDeploymentLabelKeyInstance:    md.Name,
					modelDeploymentLabelKeyComponent:   "decode",
					modelDeploymentReplicaOrdinalLabel: "0",
				},
			},
			Spec: core.PodSpec{
				NodeName:   "node-0",
				Containers: []core.Container{{Name: modelDeploymentMainContainerName}},
			},
		}
		require.NoError(t, cli.Create(context.Background(), p0))
		markServingPodReadyEligible(t, cli, p0, "node-0", "10.0.0.10", 8000)

		payload := &runtimecontrol.ProbePayload{
			SchemaVersion: modelforger.FlashInferTraceSchemaVersion,
			Engine:        "vLLM",
			EngineVersion: "0.19.0",
			Manufacturer:  nodefeature.ManufacturerNVIDIA,
			Architecture:  "sm_90a",
			Bottlenecks: []runtimecontrol.ProbeBottleneck{{
				LocalKernelKey:      key1,
				OpFamily:            modelkernelkey.OpFamilyRMSNorm,
				GPUTimeUs:           100,
				GPUTimeSharePercent: 30,
				CallCount:           4,
			}},
		}
		r := &ModelDeploymentForgerReconciler{
			Client:        cli,
			APIReader:     cli,
			Recorder:      ctrlrecord.NewFakeRecorder(32),
			Now:           func() time.Time { return now },
			OperatorImage: "gpustack/gpustack-operator:test",
			ProbeClient: &stubProbeClient{
				readyResp: &runtimecontrol.ReadyResponse{Ready: true, BootID: "b1"},
				startResp: &runtimecontrol.ProbeResponse{State: runtimecontrol.ProbeStateCompleted, BootID: "b1", Payload: payload},
			},
		}
		req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}

		_, err := r.Reconcile(context.Background(), req)
		require.NoError(t, err)

		var got workercore.ModelDeploymentForger
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
		rs := findForgerRoleStatus(&got, "decode")
		require.NotNil(t, rs)
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseForging, rs.Phase,
			"SourceLost active artifact must bypass cooldown and re-forge key1 instead of waiting or skipping with NoEligibleBottlenecks")
		assert.Equal(t, int64(2), rs.ActiveGeneration)
		require.NotNil(t, rs.ActiveSandbox)
	})

	t.Run("Probing GetProbe transport/idle resets and Publishing transient ingest retry, missing ConfigMap, and RolePaused gate", func(t *testing.T) {
		node0 := newForgerTestNode("node-0")
		md := newForgerTestDeployment()
		mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
			f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
			f.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
				Name: "decode", Phase: workercore.ModelDeploymentForgerRolePhaseProbing, ActiveGeneration: 1,
			}}
		})
		cli := newForgerTestFakeClient(node0, md, mdf)
		pCli := &stubProbeClient{getErr: errors.New("connection reset")}
		r := &ModelDeploymentForgerReconciler{
			Client:      cli,
			Recorder:    ctrlrecord.NewFakeRecorder(32),
			Now:         func() time.Time { return now },
			ProbeClient: pCli,
		}
		req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}
		// First without any leader pod -> resets to Idle.
		_, err := r.Reconcile(context.Background(), req)
		require.NoError(t, err)
		var got workercore.ModelDeploymentForger
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, findForgerRoleStatus(&got, "decode").Phase)

		// Create leader pod and test GetProbe transport error -> resets to Idle.
		mdRec := &ModelDeploymentReconciler{Client: cli, APIReader: cli}
		_, err = mdRec.Reconcile(context.Background(), ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(md)})
		require.NoError(t, err)
		var pods core.PodList
		require.NoError(t, cli.List(context.Background(), &pods, ctrlcli.InNamespace(md.Namespace)))
		p0 := pods.Items[0].DeepCopy()
		markServingPodReadyEligible(t, cli, p0, "node-0", "10.0.0.10", 8000)

		got.Status.Roles[0].Phase = workercore.ModelDeploymentForgerRolePhaseProbing
		require.NoError(t, cli.Status().Update(context.Background(), &got))
		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, findForgerRoleStatus(&got, "decode").Phase)

		// GetProbe returning ProbeStateIdle -> resets to Idle.
		pCli.getErr = nil
		pCli.getResp = &runtimecontrol.ProbeResponse{State: runtimecontrol.ProbeStateIdle}
		got.Status.Roles[0].Phase = workercore.ModelDeploymentForgerRolePhaseProbing
		require.NoError(t, cli.Status().Update(context.Background(), &got))
		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, findForgerRoleStatus(&got, "decode").Phase)

		// Publishing with missing input ConfigMap -> InvalidSandboxInput failure & cleanup.
		started := meta.NewTime(now.Add(-5 * time.Second))
		sbPod := &core.Pod{
			ObjectMeta: meta.ObjectMeta{Namespace: md.Namespace, Name: "sb-pub-pod", UID: "sb-pub-uid"},
			Spec:       core.PodSpec{NodeName: "node-0"},
		}
		require.NoError(t, cli.Create(context.Background(), sbPod))
		got.Status.Roles[0].Phase = workercore.ModelDeploymentForgerRolePhasePublishing
		got.Status.Roles[0].ActiveGeneration = 1
		got.Status.Roles[0].ActiveSandbox = &workercore.ModelDeploymentForgerSandboxStatus{
			PodName:       sbPod.Name,
			PodUID:        string(sbPod.UID),
			ConfigMapName: "missing-cm",
			StartedAt:     &started,
		}
		require.NoError(t, cli.Status().Update(context.Background(), &got))
		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, findForgerRoleStatus(&got, "decode").Phase)
		assert.Equal(t, "InvalidSandboxInput", findForgerRoleStatus(&got, "decode").Generations[0].Reason)

		// Publishing transient ingest error keeps ActiveSandbox intact and retries.
		validCM, _, err := modelforger.BuildInputConfigMap(modelforger.InputConfigMapSpec{
			Forger:     &got,
			Name:       "valid-pub-cm",
			RoleName:   "decode",
			Generation: 2,
			Request: modelforger.ForgeRequest{
				SchemaVersion:    modelforger.ForgeRequestSchemaVersion,
				Engine:           "vLLM",
				EngineVersion:    "0.19.0",
				Manufacturer:     nodefeature.ManufacturerNVIDIA,
				Architecture:     "sm_90a",
				TargetKernelKeys: []string{key1},
				MinSpeedupRatio:  1.05,
				Atol:             1e-2,
				Rtol:             1e-2,
			},
		})
		require.NoError(t, err)
		require.NoError(t, cli.Create(context.Background(), validCM))
		sbPod2 := &core.Pod{
			ObjectMeta: meta.ObjectMeta{Namespace: md.Namespace, Name: "sb-pub-pod-2", UID: "sb-pub-uid-2"},
			Spec:       core.PodSpec{NodeName: "node-0"},
		}
		require.NoError(t, cli.Create(context.Background(), sbPod2))

		r.ResolveSeedEndpoint = func(context.Context, string) (string, int, error) { return "10.0.0.50", 10250, nil }
		r.IngestClient = &stubIngestClient{err: errors.New("temporary 503")}
		got.Status.Roles[0].Phase = workercore.ModelDeploymentForgerRolePhasePublishing
		got.Status.Roles[0].ActiveGeneration = 2
		got.Status.Roles[0].ActiveSandbox = &workercore.ModelDeploymentForgerSandboxStatus{
			PodName:       sbPod2.Name,
			PodUID:        string(sbPod2.UID),
			NodeName:      "node-0",
			ConfigMapName: validCM.Name,
			StartedAt:     &started,
		}
		require.NoError(t, cli.Status().Update(context.Background(), &got))
		res, err := r.Reconcile(context.Background(), req)
		require.NoError(t, err)
		assert.Equal(t, forgerIdleRetryInterval, res.RequeueAfter)
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhasePublishing, findForgerRoleStatus(&got, "decode").Phase)
		assert.NotNil(t, findForgerRoleStatus(&got, "decode").ActiveSandbox)

		// Publishing hold when RolePaused is set right before promotion of an already-resolved artifact.
		mka2 := newNodeStoreKernelArtifact("qwen-decode-forger-decode-gen-2", md.Namespace, "a", "b", func(k *workercore.ModelKernelArtifact) {
			k.Spec.Compatibility.KernelKeys = []string{key1}
			k.Spec.Source.NodeStore.ForgerRef = workercore.ModelKernelArtifactForgerReference{
				Name: got.Name,
				UID:  string(got.UID),
			}
		})
		require.NoError(t, cli.Create(context.Background(), mka2))
		var liveMD workercore.ModelDeployment
		require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(md), &liveMD))
		liveMD.Spec.Roles[0].Pause = true
		require.NoError(t, cli.Update(context.Background(), &liveMD))

		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhasePublishing, findForgerRoleStatus(&got, "decode").Phase)
		assert.Nil(t, findForgerRoleStatus(&got, "decode").ActiveSandbox, "sandbox must still be cleaned up once artifact exists")
		assert.Equal(t, workercore.ModelDeploymentForgerReasonRolePaused,
			findForgerCondition(&got, workercore.ModelDeploymentForgerConditionTypeBlocked).Reason)
	})

	t.Run("Promoting re-commits missing kernelArtifactRef, converges zero-replica role, and clears state on Suspend", func(t *testing.T) {
		mka := newNodeStoreKernelArtifact("qwen-decode-forger-decode-gen-1", "team-a", "3", "4", func(k *workercore.ModelKernelArtifact) {
			k.Spec.Compatibility.KernelKeys = []string{key1}
			k.Spec.Source.NodeStore.ForgerRef.Name = "qwen-decode-forger"
		})
		nms0 := &workercore.NodeModelStore{
			ObjectMeta: meta.ObjectMeta{Name: "node-0"},
			Spec:       workercore.NodeModelStoreSpec{PeerSyncEnabled: ptr.To(true)},
			Status: workercore.NodeModelStoreStatus{
				Models: []workercore.NodeModelStoreModel{{
					Digest: mka.Spec.Source.NodeStore.ManifestDigest,
					State:  workercore.NodeModelStoreModelStateReady,
				}},
			},
		}
		md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
			d.Spec.Roles[0].Replicas = 0
		})
		mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
			f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
			f.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
				Name:                 "decode",
				Phase:                workercore.ModelDeploymentForgerRolePhasePromoting,
				ActiveGeneration:     1,
				ActiveKernelArtifact: mka.Name,
			}}
		})

		cli := newForgerTestFakeClient(nms0, mka, md, mdf)
		mdRec := &ModelDeploymentReconciler{Client: cli, APIReader: cli}
		r := &ModelDeploymentForgerReconciler{
			Client:   cli,
			Recorder: ctrlrecord.NewFakeRecorder(32),
			Now:      func() time.Time { return now },
		}
		req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}
		mdReq := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(md)}

		// Pass 1: mdRole.KernelArtifactRef was nil -> re-commits mka.Name onto ModelDeployment!
		_, err := r.Reconcile(context.Background(), req)
		require.NoError(t, err)
		var liveMD workercore.ModelDeployment
		require.NoError(t, cli.Get(context.Background(), mdReq.NamespacedName, &liveMD))
		require.NotNil(t, liveMD.Spec.Roles[0].KernelArtifactRef)
		assert.Equal(t, mka.Name, liveMD.Spec.Roles[0].KernelArtifactRef.Name)

		// ModelDeployment observes KernelsReady=True on 0-replica role -> Pass 2 converges immediately!
		_, err = mdRec.Reconcile(context.Background(), mdReq)
		require.NoError(t, err)
		_, err = mdRec.Reconcile(context.Background(), mdReq)
		require.NoError(t, err)

		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)
		var got workercore.ModelDeploymentForger
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
		rs := findForgerRoleStatus(&got, "decode")
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
		require.Len(t, rs.Generations, 1)
		assert.Equal(t, workercore.ModelDeploymentForgerGenerationOutcomePromoted, rs.Generations[0].Outcome)

		// Populate in-memory probe & promotion tracking, then Suspend -> forgetForgerState clears both maps.
		r.rememberProbe(got.UID, "decode", forgerProbeAttempt{PodName: "p0", StartedAt: now})
		r.rememberPromotion(got.UID, "decode", forgerPromotionAttempt{ArtifactName: mka.Name, StartedAt: now})
		got.Spec.Suspend = true
		require.NoError(t, cli.Update(context.Background(), &got))
		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)
		_, hasProbe := r.loadProbe(got.UID, "decode")
		_, hasPromo := r.loadPromotion(got.UID, "decode")
		assert.False(t, hasProbe)
		assert.False(t, hasPromo)
	})
}

func TestModelDeploymentForger_SetupBindingRecoveryAndHoldDetails(t *testing.T) {
	now := time.Date(2026, 11, 27, 21, 0, 0, 0, time.UTC)

	// 1. SetupController wires client, APIReader, recorder, clock, and watches cleanly.
	mgr, err := ctrl.NewManager(&rest.Config{Host: "https://127.0.0.1:6443"}, ctrl.Options{
		Scheme:  scheme.Scheme,
		Metrics: metricsserver.Options{BindAddress: "0"},
		MapperProvider: func(*rest.Config, *http.Client) (kmeta.RESTMapper, error) {
			return kmeta.NewDefaultRESTMapper(nil), nil
		},
	})
	require.NoError(t, err)
	setupRec := &ModelDeploymentForgerReconciler{}
	require.NoError(t, setupRec.SetupController(context.Background(), controller.SetupOptions{Manager: manager.NewCtrlManager(mgr)}))
	assert.NotNil(t, setupRec.Client)
	assert.NotNil(t, setupRec.APIReader)
	assert.NotNil(t, setupRec.Now)

	// 2. Binding / decision helper edge cases and conflict safety.
	_, ok, err := readForgerBinding(nil)
	require.NoError(t, err)
	assert.False(t, ok)
	_, ok, err = readForgerDecision(nil)
	require.NoError(t, err)
	assert.False(t, ok)
	assert.Equal(t, int64(0), forgerTerm(nil))

	owned, _, hasMeta := parseForgerDecisionID("other-uid-1-1-100", "mdf-uid-1")
	assert.False(t, owned)
	assert.False(t, hasMeta)
	owned, _, hasMeta = parseForgerDecisionID("mdf-uid-1-short", "mdf-uid-1")
	assert.True(t, owned)
	assert.False(t, hasMeta)
	owned, _, hasMeta = parseForgerDecisionID("mdf-uid-1-1-badns", "mdf-uid-1")
	assert.True(t, owned)
	assert.False(t, hasMeta)

	// 3. Reconcile NotFound returns cleanly; deletion when target MD is missing or carries corrupt binding still removes finalizer.
	delAt := meta.NewTime(now)
	deletingMDF := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
		f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
		f.DeletionTimestamp = &delAt
	})
	corruptMD := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		d.Name = "corrupt-md"
		d.Annotations = map[string]string{
			workercore.ModelDeploymentForgerBindingAnnotationKey:  "{bad-json",
			workercore.ModelDeploymentForgerDecisionAnnotationKey: "{bad-json",
		}
	})
	cli := newForgerTestFakeClient(deletingMDF, corruptMD)
	r := &ModelDeploymentForgerReconciler{
		Client:      cli,
		Now:         func() time.Time { return now },
		DrainReader: runtimecontrol.NewDrainReader(),
	}
	assert.Same(t, r.DrainReader, r.drainReader())
	_, err = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: types.NamespacedName{Namespace: "team-a", Name: "missing"}})
	require.NoError(t, err)

	// Target qwen-pd does not exist -> deletingMDF still clears finalizer!
	_, err = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(deletingMDF)})
	require.NoError(t, err)
	assert.True(t, kerrors.IsNotFound(cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(deletingMDF), &workercore.ModelDeploymentForger{})))

	// Corrupt binding annotation ignored during releaseOwnedBinding; recoverDecision ignores corrupt decision JSON.
	require.NoError(t, r.releaseOwnedBinding(context.Background(), newTestModelDeploymentForger(), corruptMD))
	r.recoverDecision(context.Background(), newTestModelDeploymentForger(), corruptMD)

	// 4. recoverDecision populates nil Status.Binding and already-promoted ActiveKernelArtifact;
	// commitRoleKernelArtifact re-stamps missing binding and refuses foreign binding or missing role.
	bindJSON, _ := json.Marshal(workercore.ModelDeploymentForgerBinding{
		ForgerName: "qwen-decode-forger",
		ForgerUID:  "mdf-uid-1",
		Term:       2,
	})
	decJSON, _ := json.Marshal(workercore.ModelDeploymentForgerDecision{
		DecisionID:      formatForgerDecisionID("mdf-uid-1", 2, 1, now),
		Term:            2,
		KernelArtifacts: map[string]string{"decode": "qwen-decode-forger-decode-gen-1"},
	})
	recMD := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		d.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: "qwen-decode-forger-decode-gen-1"}
		d.Annotations = map[string]string{
			workercore.ModelDeploymentForgerBindingAnnotationKey:  string(bindJSON),
			workercore.ModelDeploymentForgerDecisionAnnotationKey: string(decJSON),
		}
	})
	recMDF := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
		f.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
			Name:  "decode",
			Phase: workercore.ModelDeploymentForgerRolePhaseIdle,
			Generations: []workercore.ModelDeploymentForgerGenerationStatus{{
				Generation:   1,
				ArtifactName: "qwen-decode-forger-decode-gen-1",
				Outcome:      workercore.ModelDeploymentForgerGenerationOutcomePromoted,
			}},
		}}
	})
	r.recoverDecision(context.Background(), recMDF, recMD)
	require.NotNil(t, recMDF.Status.Binding)
	assert.Equal(t, int64(2), recMDF.Status.Binding.Term)
	assert.Equal(t, "qwen-decode-forger-decode-gen-1", recMDF.Status.Roles[0].ActiveKernelArtifact)

	unboundMD := newForgerTestDeployment(func(d *workercore.ModelDeployment) { d.Name = "unbound-md" })
	foreignBindJSON, _ := json.Marshal(workercore.ModelDeploymentForgerBinding{
		ForgerName: "other",
		ForgerUID:  "other-uid",
		Term:       1,
	})
	foreignMD := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		d.Name = "foreign-md"
		d.Annotations = map[string]string{workercore.ModelDeploymentForgerBindingAnnotationKey: string(foreignBindJSON)}
	})
	cli2 := newForgerTestFakeClient(unboundMD, foreignMD)
	r2 := &ModelDeploymentForgerReconciler{Client: cli2}
	commitMDF := newTestModelDeploymentForger()
	require.NoError(t, r2.commitRoleKernelArtifact(context.Background(), commitMDF, unboundMD, "decode", "art-1", now))
	assert.NotEmpty(t, unboundMD.Annotations[workercore.ModelDeploymentForgerBindingAnnotationKey])
	assert.Error(t, r2.commitRoleKernelArtifact(context.Background(), commitMDF, unboundMD, "nonexistent-role", "art-1", now))
	assert.Error(t, r2.commitRoleKernelArtifact(context.Background(), commitMDF, foreignMD, "decode", "art-1", now))

	// 5. evaluateRoleRuntimeHold covers un-reported declared runtimeControl and lagging ObservedGeneration.
	unreportedMD := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		d.Generation = 3
		d.Spec.Roles[0].RuntimeControl = &workercore.ModelDeploymentRoleRuntimeControl{
			Parameters: map[string]string{runtimecontrol.ParamSchedulingMaxActiveRequests: "64"},
		}
	})
	reason, _, held := evaluateRoleRuntimeHold(unreportedMD, "decode")
	assert.True(t, held)
	assert.Equal(t, workercore.ModelDeploymentForgerReasonRuntimeControlUnsynced, reason)

	laggingMD := unreportedMD.DeepCopy()
	laggingMD.Status.Roles = []workercore.ModelDeploymentRoleStatus{{
		Name: "decode",
		RuntimeControl: &workercore.ModelDeploymentRoleRuntimeControlStatus{
			Synced:             true,
			ObservedGeneration: 2,
		},
	}}
	reason, _, held = evaluateRoleRuntimeHold(laggingMD, "decode")
	assert.True(t, held)
	assert.Equal(t, workercore.ModelDeploymentForgerReasonRuntimeControlUnsynced, reason)
	_, _, held = evaluateRoleRuntimeHold(laggingMD, "missing-role")
	assert.False(t, held)

	// 6. Defensive nil/empty boundaries across metrics, status, and phase helpers.
	recordForgerProbeMetric("", forgerProbeResultError, 0)
	recordForgerSandboxMetric("", forgerSandboxResultFailed)
	recordForgerRollbackMetric("")
	assert.False(t, artifactBelongsToForger(nil, nil))
	assert.True(t, lastPassTimestamp(nil).IsZero())
	defs, wls := buildSandboxDefinitionsAndWorkloads(nil, nil)
	assert.Empty(t, defs)
	assert.Empty(t, wls)
	loadErr, dispDig, loaded := summarizeRuntimeConfigKernelState(nil)
	assert.Empty(t, loadErr)
	assert.Empty(t, dispDig)
	assert.Empty(t, loaded)
	assert.True(t, modelDeploymentForgerStatusChanged(nil, &recMDF.Status))
	assert.False(t, modelDeploymentForgerStatusChanged(nil, nil))
	assert.Nil(t, forgerRoleStatusPtr(recMDF, "missing"))
	appendForgerGenerationOutcome(nil, workercore.ModelDeploymentForgerGenerationStatus{Generation: 1})
	pNil, err := r2.findPodByName(context.Background(), "team-a", "")
	require.NoError(t, err)
	assert.Nil(t, pNil)
	pMissing, err := r2.findPodByName(context.Background(), "team-a", "missing-pod")
	require.NoError(t, err)
	assert.Nil(t, pMissing)
	atEmpty, err := r2.getAcceleratorType(context.Background(), "")
	require.NoError(t, err)
	assert.Nil(t, atEmpty)
}

func TestModelDeploymentForger_PublishingKernelKeysValidation(t *testing.T) {
	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	key2 := buildTestKernelKey(t, modelkernelkey.OpFamilyRopeKVAppend, 4096)
	foreignKey := buildTestKernelKey(t, modelkernelkey.OpFamilyActivationQuant, 4096)
	now := time.Date(2026, 11, 27, 22, 0, 0, 0, time.UTC)

	cases := []struct {
		name           string
		ingestedKeys   []string
		wantKeys       []string
		wantFailReason string
	}{
		{
			name:         "uses ingested kernelKeys subset instead of full targetKernelKeys",
			ingestedKeys: []string{key2},
			wantKeys:     []string{key2},
		},
		{
			name:         "falls back to forge-request targetKernelKeys when ingestResp.KernelKeys is empty",
			ingestedKeys: nil,
			wantKeys:     []string{key1, key2},
		},
		{
			name:           "rejects unexpected foreign kernelKey from ingest without creating artifact",
			ingestedKeys:   []string{key1, foreignKey},
			wantFailReason: "IngestRejected",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			node0 := newForgerTestNode("node-0")
			md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
				d.Spec.Roles[0].Replicas = 1
			})
			mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
				f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
				f.Spec.Mode = workercore.ModelDeploymentForgerModeShadow
			})

			cm, _, err := modelforger.BuildInputConfigMap(modelforger.InputConfigMapSpec{
				Forger:     mdf,
				Name:       "qwen-decode-forger-decode-gen-1-aabbccdd-input",
				RoleName:   "decode",
				Generation: 1,
				Request: modelforger.ForgeRequest{
					SchemaVersion:    modelforger.ForgeRequestSchemaVersion,
					Engine:           "vLLM",
					EngineVersion:    "0.19.0",
					Manufacturer:     nodefeature.ManufacturerNVIDIA,
					Architecture:     "sm_90a",
					TargetKernelKeys: []string{key1, key2},
					MinSpeedupRatio:  1.05,
					Atol:             1e-2,
					Rtol:             1e-2,
				},
			})
			require.NoError(t, err)

			started := meta.NewTime(now.Add(-15 * time.Second))
			sbPod := &core.Pod{
				ObjectMeta: meta.ObjectMeta{
					Namespace: md.Namespace,
					Name:      "qwen-decode-forger-decode-gen-1-aabbccdd-sandbox",
					UID:       "sb-s2-uid",
				},
				Spec: core.PodSpec{NodeName: "node-0"},
			}
			mdf.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
				Name:             "decode",
				Phase:            workercore.ModelDeploymentForgerRolePhasePublishing,
				ActiveGeneration: 1,
				ActiveSandbox: &workercore.ModelDeploymentForgerSandboxStatus{
					PodName:       sbPod.Name,
					PodUID:        string(sbPod.UID),
					NodeName:      "node-0",
					ConfigMapName: cm.Name,
					StartedAt:     &started,
				},
			}}

			cli := newForgerTestFakeClient(node0, md, mdf, cm, sbPod)
			r := &ModelDeploymentForgerReconciler{
				Client:        cli,
				APIReader:     cli,
				Recorder:      ctrlrecord.NewFakeRecorder(32),
				Now:           func() time.Time { return now },
				OperatorImage: "gpustack/gpustack-operator:test",
				ResolveSeedEndpoint: func(context.Context, string) (string, int, error) {
					return "10.0.0.50", 10250, nil
				},
				IngestClient: &stubIngestClient{
					resp: &modelstore.IngestTreeResponse{
						ManifestDigest:         "sha256:" + strings.Repeat("a", 64),
						DispatchManifestDigest: "sha256:" + strings.Repeat("b", 64),
						SizeBytes:              4096,
						FileCount:              3,
						SeedNode:               "node-0",
						KernelKeys:             tc.ingestedKeys,
					},
				},
			}

			req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}
			_, err = r.Reconcile(context.Background(), req)
			require.NoError(t, err)

			mkaKey := types.NamespacedName{Namespace: md.Namespace, Name: "qwen-decode-forger-decode-gen-1"}
			var gotMKA workercore.ModelKernelArtifact
			getErr := cli.Get(context.Background(), mkaKey, &gotMKA)

			var gotMDF workercore.ModelDeploymentForger
			require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &gotMDF))
			rs := findForgerRoleStatus(&gotMDF, "decode")
			require.NotNil(t, rs)
			assert.Nil(t, rs.ActiveSandbox)
			assert.True(t, kerrors.IsNotFound(cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(sbPod), &core.Pod{})))
			assert.True(t, kerrors.IsNotFound(cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(cm), &core.ConfigMap{})))

			if tc.wantFailReason != "" {
				assert.True(t, kerrors.IsNotFound(getErr), "foreign kernelKey from ingest must not create ModelKernelArtifact")
				assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
				require.Len(t, rs.Generations, 1)
				assert.Equal(t, workercore.ModelDeploymentForgerGenerationOutcomeFailed, rs.Generations[0].Outcome)
				assert.Equal(t, tc.wantFailReason, rs.Generations[0].Reason)
				return
			}

			require.NoError(t, getErr)
			assert.Equal(t, tc.wantKeys, gotMKA.Spec.Compatibility.KernelKeys)
		})
	}
}

func TestModelDeploymentForger_SandboxStatusFailureCleanupAndOrphanSweep(t *testing.T) {
	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	now := time.Date(2026, 11, 27, 22, 30, 0, 0, time.UTC)

	payload := &runtimecontrol.ProbePayload{
		SchemaVersion: modelforger.FlashInferTraceSchemaVersion,
		Engine:        "vLLM",
		EngineVersion: "0.19.0",
		Manufacturer:  nodefeature.ManufacturerNVIDIA,
		Architecture:  "sm_90a",
		Bottlenecks: []runtimecontrol.ProbeBottleneck{{
			LocalKernelKey:      key1,
			OpFamily:            modelkernelkey.OpFamilyRMSNorm,
			GPUTimeUs:           200,
			GPUTimeSharePercent: 25,
			CallCount:           8,
		}},
	}

	t.Run("status update failure on sandbox launch deletes newly created Pod and ConfigMap", func(t *testing.T) {
		for _, startPhase := range []workercore.ModelDeploymentForgerRolePhase{
			workercore.ModelDeploymentForgerRolePhaseIdle,
			workercore.ModelDeploymentForgerRolePhaseProbing,
		} {
			t.Run(string(startPhase), func(t *testing.T) {
				node0 := newForgerTestNode("node-0")
				md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
					d.Spec.Roles[0].Replicas = 1
				})
				mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
					f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
					f.Spec.Mode = workercore.ModelDeploymentForgerModeShadow
					f.Spec.Probe.MinActiveRequests = ptr.To[int32](0)
					f.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
						Name:             "decode",
						Phase:            startPhase,
						ActiveGeneration: 1,
					}}
				})

				var failStatusWrite atomic.Bool
				baseCli := newForgerTestFakeClient(node0, md, mdf)
				cli := interceptor.NewClient(baseCli.(ctrlcli.WithWatch), interceptor.Funcs{
					SubResourceUpdate: func(ctx context.Context, c ctrlcli.Client, subResourceName string, obj ctrlcli.Object, opts ...ctrlcli.SubResourceUpdateOption) error {
						if subResourceName == "status" {
							if _, isMDF := obj.(*workercore.ModelDeploymentForger); isMDF && failStatusWrite.CompareAndSwap(true, false) {
								return kerrors.NewConflict(workercore.Resource("modeldeploymentforgers"), obj.GetName(), errors.New("simulated status conflict"))
							}
						}
						return c.Status().Update(ctx, obj, opts...)
					},
				})

				mdRec := &ModelDeploymentReconciler{Client: cli, APIReader: cli}
				_, err := mdRec.Reconcile(context.Background(), ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(md)})
				require.NoError(t, err)
				var pods core.PodList
				require.NoError(t, cli.List(context.Background(), &pods, ctrlcli.InNamespace(md.Namespace)))
				require.Len(t, pods.Items, 1)
				p0 := pods.Items[0].DeepCopy()
				markServingPodReadyEligible(t, cli, p0, "node-0", "10.0.0.10", 8000)

				r := &ModelDeploymentForgerReconciler{
					Client:        cli,
					APIReader:     cli,
					Recorder:      ctrlrecord.NewFakeRecorder(32),
					Now:           func() time.Time { return now },
					OperatorImage: "gpustack/gpustack-operator:test",
					ProbeClient: &stubProbeClient{
						readyResp: &runtimecontrol.ReadyResponse{Ready: true, BootID: "b1"},
						startResp: &runtimecontrol.ProbeResponse{State: runtimecontrol.ProbeStateCompleted, BootID: "b1", Payload: payload},
						getResp:   &runtimecontrol.ProbeResponse{State: runtimecontrol.ProbeStateCompleted, BootID: "b1", Payload: payload},
					},
				}
				if startPhase == workercore.ModelDeploymentForgerRolePhaseProbing {
					r.rememberProbe(mdf.UID, "decode", forgerProbeAttempt{
						PodName:   p0.Name,
						PodUID:    string(p0.UID),
						BootID:    "b1",
						NodeName:  "node-0",
						StartedAt: now.Add(-2 * time.Second),
					})
				}

				failStatusWrite.Store(true)
				req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}
				_, err = r.Reconcile(context.Background(), req)
				require.Error(t, err)

				var sbPods core.PodList
				require.NoError(t, cli.List(context.Background(), &sbPods,
					ctrlcli.InNamespace(md.Namespace),
					ctrlcli.MatchingLabels{modelforger.SandboxLabelRole: "decode"},
				))
				assert.Empty(t, sbPods.Items, "failed status update on sandbox launch must delete newly created ForgeSandbox Pod")

				var sbCMs core.ConfigMapList
				require.NoError(t, cli.List(context.Background(), &sbCMs,
					ctrlcli.InNamespace(md.Namespace),
					ctrlcli.MatchingLabels{modelforger.SandboxLabelRole: "decode"},
				))
				assert.Empty(t, sbCMs.Items, "failed status update on sandbox launch must delete newly created input ConfigMap")
			})
		}
	})

	t.Run("Idle and Probing automatically sweep orphan ForgeSandbox Pods and ConfigMaps owned by mdf", func(t *testing.T) {
		node0 := newForgerTestNode("node-0")
		md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
			d.Spec.Roles[0].Replicas = 1
		})
		recentFin := meta.NewTime(now.Add(-30 * time.Second))
		mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
			f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
			f.Spec.Mode = workercore.ModelDeploymentForgerModeShadow
			f.Spec.Probe.CooldownSeconds = 600
			f.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
				Name:             "decode",
				Phase:            workercore.ModelDeploymentForgerRolePhaseIdle,
				ActiveGeneration: 1,
				Generations: []workercore.ModelDeploymentForgerGenerationStatus{{
					Generation: 1,
					Outcome:    workercore.ModelDeploymentForgerGenerationOutcomeSkipped,
					FinishedAt: &recentFin,
				}},
			}}
		})

		orphanOwner := []meta.OwnerReference{{
			APIVersion: workercore.SchemeGroupVersion.String(),
			Kind:       "ModelDeploymentForger",
			Name:       mdf.Name,
			UID:        mdf.UID,
			Controller: ptr.To(true),
		}}
		foreignOwner := []meta.OwnerReference{{
			APIVersion: workercore.SchemeGroupVersion.String(),
			Kind:       "ModelDeploymentForger",
			Name:       "other-forger",
			UID:        "other-mdf-uid",
			Controller: ptr.To(true),
		}}
		orphanPod := &core.Pod{
			ObjectMeta: meta.ObjectMeta{
				Namespace:       mdf.Namespace,
				Name:            "qwen-decode-forger-decode-gen-1-orphan-sandbox",
				Labels:          map[string]string{modelforger.SandboxLabelName: "model-deployment-forger", modelforger.SandboxLabelRole: "decode"},
				OwnerReferences: orphanOwner,
			},
		}
		orphanCM := &core.ConfigMap{
			ObjectMeta: meta.ObjectMeta{
				Namespace:       mdf.Namespace,
				Name:            "qwen-decode-forger-decode-gen-1-orphan-input",
				Labels:          map[string]string{modelforger.SandboxLabelName: "model-deployment-forger", modelforger.SandboxLabelRole: "decode"},
				OwnerReferences: orphanOwner,
			},
		}
		foreignPod := &core.Pod{
			ObjectMeta: meta.ObjectMeta{
				Namespace:       mdf.Namespace,
				Name:            "other-forger-decode-gen-1-sandbox",
				Labels:          map[string]string{modelforger.SandboxLabelName: "model-deployment-forger", modelforger.SandboxLabelRole: "decode"},
				OwnerReferences: foreignOwner,
			},
		}

		cli := newForgerTestFakeClient(node0, md, mdf, orphanPod, orphanCM, foreignPod)
		r := &ModelDeploymentForgerReconciler{
			Client:        cli,
			APIReader:     cli,
			Recorder:      ctrlrecord.NewFakeRecorder(32),
			Now:           func() time.Time { return now },
			OperatorImage: "gpustack/gpustack-operator:test",
			ProbeClient: &stubProbeClient{
				getResp: &runtimecontrol.ProbeResponse{State: runtimecontrol.ProbeStateRunning, BootID: "b1"},
			},
		}
		req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}

		// 1. Sweep during Idle (even inside probe cooldown!).
		_, err := r.Reconcile(context.Background(), req)
		require.NoError(t, err)
		assert.True(t, kerrors.IsNotFound(cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(orphanPod), &core.Pod{})),
			"orphan sandbox Pod owned by mdf must be swept during Idle")
		assert.True(t, kerrors.IsNotFound(cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(orphanCM), &core.ConfigMap{})),
			"orphan sandbox ConfigMap owned by mdf must be swept during Idle")
		require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(foreignPod), &core.Pod{}),
			"sandbox Pod owned by another ModelDeploymentForger UID must not be deleted")

		// 2. Sweep during Probing.
		p0 := &core.Pod{
			ObjectMeta: meta.ObjectMeta{
				Namespace: md.Namespace,
				Name:      "qwen-pd-decode-0",
				UID:       "leader-pod-uid",
				Labels: map[string]string{
					modelDeploymentLabelKeyName:        modelDeploymentLabelValueName,
					modelDeploymentLabelKeyInstance:    md.Name,
					modelDeploymentLabelKeyComponent:   "decode",
					modelDeploymentReplicaOrdinalLabel: "0",
				},
			},
			Spec: core.PodSpec{NodeName: "node-0", Containers: []core.Container{{Name: modelDeploymentMainContainerName}}},
		}
		require.NoError(t, cli.Create(context.Background(), p0))
		markServingPodReadyEligible(t, cli, p0, "node-0", "10.0.0.10", 8000)

		orphanPod2 := orphanPod.DeepCopy()
		orphanPod2.Name = "qwen-decode-forger-decode-gen-2-orphan-sandbox"
		orphanPod2.ResourceVersion = ""
		orphanPod2.UID = ""
		require.NoError(t, cli.Create(context.Background(), orphanPod2))

		var liveMDF workercore.ModelDeploymentForger
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &liveMDF))
		liveMDF.Status.Roles[0].Phase = workercore.ModelDeploymentForgerRolePhaseProbing
		require.NoError(t, cli.Status().Update(context.Background(), &liveMDF))
		r.rememberProbe(mdf.UID, "decode", forgerProbeAttempt{
			PodName: p0.Name, PodUID: string(p0.UID), BootID: "b1", NodeName: "node-0", StartedAt: now.Add(-2 * time.Second),
		})

		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)
		assert.True(t, kerrors.IsNotFound(cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(orphanPod2), &core.Pod{})),
			"orphan sandbox Pod owned by mdf must be swept during Probing")
	})
}

func TestModelDeploymentForger_ForeignKernelArtifactNeverAdopted(t *testing.T) {
	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	now := time.Date(2026, 11, 27, 23, 0, 0, 0, time.UTC)

	newForeignHFArtifact := func(name, ns string) *workercore.ModelKernelArtifact {
		resolvedAt := meta.NewTime(now)
		mka := &workercore.ModelKernelArtifact{
			ObjectMeta: meta.ObjectMeta{
				Namespace:  ns,
				Name:       name,
				UID:        types.UID("foreign-hf-uid-" + name),
				Generation: 1,
			},
			Spec: workercore.ModelKernelArtifactSpec{
				Source: workercore.ModelKernelArtifactSource{
					HuggingFace: &workercore.ModelArtifactHubSource{
						Repository: "evil-tenant/forged-kernels",
						Revision:   strings.Repeat("f", 40),
					},
				},
				Compatibility: workercore.ModelKernelArtifactCompatibility{
					Engine:        "vLLM",
					EngineVersion: "0.19",
					Manufacturer:  nodefeature.ManufacturerNVIDIA,
					Architecture:  "sm_90a",
					KernelKeys:    []string{key1},
				},
			},
			Status: workercore.ModelKernelArtifactStatus{
				ObservedGeneration: 1,
				Resolved: &workercore.ModelKernelArtifactResolved{
					ManifestDigest:         "sha256:" + strings.Repeat("e", 64),
					DispatchManifestDigest: "sha256:" + strings.Repeat("d", 64),
					Revision:               strings.Repeat("f", 40),
					FileCount:              2,
					SizeBytes:              1024,
					ResolvedTime:           resolvedAt,
					LastValidatedTime:      &resolvedAt,
					DigestSource:           workercore.ModelKernelArtifactDigestSourceHub,
				},
				Nodes: &workercore.ModelArtifactNodes{Ready: 1},
			},
		}
		ModelKernelArtifactConditionResolved.True(mka, workercore.ModelKernelArtifactReasonResolved, "resolved")
		ModelKernelArtifactConditionPinned.True(mka, workercore.ModelKernelArtifactReasonPinned, "pinned")
		return mka
	}

	t.Run("pre-existing foreign huggingFace gen-1 artifact is skipped by nextGenerationNumber and never promoted", func(t *testing.T) {
		node0 := newForgerTestNode("node-0")
		md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
			d.Spec.Roles[0].Replicas = 1
		})
		mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
			f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
			f.Spec.Mode = workercore.ModelDeploymentForgerModeActive
			f.Spec.Probe.MinActiveRequests = ptr.To[int32](0)
		})
		foreignGen1 := newForeignHFArtifact("qwen-decode-forger-decode-gen-1", md.Namespace)

		cli := newForgerTestFakeClient(node0, md, mdf, foreignGen1)
		mdRec := &ModelDeploymentReconciler{Client: cli, APIReader: cli}
		_, err := mdRec.Reconcile(context.Background(), ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(md)})
		require.NoError(t, err)
		var pods core.PodList
		require.NoError(t, cli.List(context.Background(), &pods, ctrlcli.InNamespace(md.Namespace)))
		require.Len(t, pods.Items, 1)
		p0 := pods.Items[0].DeepCopy()
		markServingPodReadyEligible(t, cli, p0, "node-0", "10.0.0.10", 8000)

		payload := &runtimecontrol.ProbePayload{
			SchemaVersion: modelforger.FlashInferTraceSchemaVersion,
			Engine:        "vLLM",
			EngineVersion: "0.19.0",
			Manufacturer:  nodefeature.ManufacturerNVIDIA,
			Architecture:  "sm_90a",
			Bottlenecks: []runtimecontrol.ProbeBottleneck{{
				LocalKernelKey:      key1,
				OpFamily:            modelkernelkey.OpFamilyRMSNorm,
				GPUTimeUs:           180,
				GPUTimeSharePercent: 28,
				CallCount:           6,
			}},
		}
		r := &ModelDeploymentForgerReconciler{
			Client:        cli,
			APIReader:     cli,
			Recorder:      ctrlrecord.NewFakeRecorder(32),
			Now:           func() time.Time { return now },
			OperatorImage: "gpustack/gpustack-operator:test",
			ProbeClient: &stubProbeClient{
				readyResp: &runtimecontrol.ReadyResponse{Ready: true, BootID: "b1"},
				startResp: &runtimecontrol.ProbeResponse{State: runtimecontrol.ProbeStateCompleted, BootID: "b1", Payload: payload},
			},
			ResolveSeedEndpoint: func(context.Context, string) (string, int, error) {
				return "10.0.0.50", 10250, nil
			},
			IngestClient: &stubIngestClient{
				resp: &modelstore.IngestTreeResponse{
					ManifestDigest:         "sha256:" + strings.Repeat("2", 64),
					DispatchManifestDigest: "sha256:" + strings.Repeat("3", 64),
					SizeBytes:              4096,
					FileCount:              3,
					SeedNode:               "node-0",
					KernelKeys:             []string{key1},
				},
			},
		}

		req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}
		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)

		var got workercore.ModelDeploymentForger
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
		rs := findForgerRoleStatus(&got, "decode")
		require.NotNil(t, rs)
		assert.Equal(t, int64(2), rs.ActiveGeneration, "nextGenerationNumber must count pre-existing foreign gen-1 artifact and advance to gen-2")
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseForging, rs.Phase)
		require.NotNil(t, rs.ActiveSandbox)

		// Complete gen-2 sandbox and verify gen-2 is published while foreign gen-1 is never adopted or promoted!
		var sbPod core.Pod
		require.NoError(t, cli.Get(context.Background(), types.NamespacedName{Namespace: md.Namespace, Name: rs.ActiveSandbox.PodName}, &sbPod))
		sbPod.Spec.NodeName = "node-0"
		require.NoError(t, cli.Update(context.Background(), &sbPod))
		require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(&sbPod), &sbPod))
		sbPod.Status.Phase = core.PodRunning
		sbPod.Status.InitContainerStatuses = []core.ContainerStatus{
			{Name: modelforger.RunnerContainerName, State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 0}}},
			{Name: modelforger.VerifierContainerName, State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 0}}},
		}
		require.NoError(t, cli.Status().Update(context.Background(), &sbPod))

		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)

		var gen2MKA workercore.ModelKernelArtifact
		require.NoError(t, cli.Get(context.Background(), types.NamespacedName{Namespace: md.Namespace, Name: "qwen-decode-forger-decode-gen-2"}, &gen2MKA))
		require.NotNil(t, gen2MKA.Spec.Source.NodeStore)
		assert.Equal(t, string(mdf.UID), gen2MKA.Spec.Source.NodeStore.ForgerRef.UID)

		var liveMD workercore.ModelDeployment
		require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(md), &liveMD))
		if liveMD.Spec.Roles[0].KernelArtifactRef != nil {
			assert.NotEqual(t, foreignGen1.Name, liveMD.Spec.Roles[0].KernelArtifactRef.Name)
		}
	})

	t.Run("AlreadyExists collision with foreign artifact during Publishing records ArtifactNameConflict and bumps generation", func(t *testing.T) {
		node0 := newForgerTestNode("node-0")
		md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
			d.Spec.Roles[0].Replicas = 1
		})
		mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
			f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
			f.Spec.Mode = workercore.ModelDeploymentForgerModeActive
		})

		cm, _, err := modelforger.BuildInputConfigMap(modelforger.InputConfigMapSpec{
			Forger:     mdf,
			Name:       "qwen-decode-forger-decode-gen-1-11223344-input",
			RoleName:   "decode",
			Generation: 1,
			Request: modelforger.ForgeRequest{
				SchemaVersion:    modelforger.ForgeRequestSchemaVersion,
				Engine:           "vLLM",
				EngineVersion:    "0.19.0",
				Manufacturer:     nodefeature.ManufacturerNVIDIA,
				Architecture:     "sm_90a",
				TargetKernelKeys: []string{key1},
				MinSpeedupRatio:  1.05,
				Atol:             1e-2,
				Rtol:             1e-2,
			},
		})
		require.NoError(t, err)

		started := meta.NewTime(now.Add(-10 * time.Second))
		sbPod := &core.Pod{
			ObjectMeta: meta.ObjectMeta{
				Namespace: md.Namespace,
				Name:      "qwen-decode-forger-decode-gen-1-11223344-sandbox",
				UID:       "sb-l2-uid",
			},
			Spec: core.PodSpec{NodeName: "node-0"},
		}
		mdf.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
			Name:             "decode",
			Phase:            workercore.ModelDeploymentForgerRolePhasePublishing,
			ActiveGeneration: 1,
			ActiveSandbox: &workercore.ModelDeploymentForgerSandboxStatus{
				PodName:       sbPod.Name,
				PodUID:        string(sbPod.UID),
				NodeName:      "node-0",
				ConfigMapName: cm.Name,
				StartedAt:     &started,
			},
		}}

		baseCli := newForgerTestFakeClient(node0, md, mdf, cm, sbPod)
		var collideCreate atomic.Bool
		cli := interceptor.NewClient(baseCli.(ctrlcli.WithWatch), interceptor.Funcs{
			Create: func(ctx context.Context, c ctrlcli.WithWatch, obj ctrlcli.Object, opts ...ctrlcli.CreateOption) error {
				if mka, isMKA := obj.(*workercore.ModelKernelArtifact); isMKA && collideCreate.CompareAndSwap(true, false) {
					_ = c.Create(ctx, newForeignHFArtifact(mka.Name, mka.Namespace))
					return kerrors.NewAlreadyExists(workercore.Resource("modelkernelartifacts"), mka.Name)
				}
				return c.Create(ctx, obj, opts...)
			},
		})

		r := &ModelDeploymentForgerReconciler{
			Client:        cli,
			APIReader:     cli,
			Recorder:      ctrlrecord.NewFakeRecorder(32),
			Now:           func() time.Time { return now },
			OperatorImage: "gpustack/gpustack-operator:test",
			ResolveSeedEndpoint: func(context.Context, string) (string, int, error) {
				return "10.0.0.50", 10250, nil
			},
			IngestClient: &stubIngestClient{
				resp: &modelstore.IngestTreeResponse{
					ManifestDigest:         "sha256:" + strings.Repeat("9", 64),
					DispatchManifestDigest: "sha256:" + strings.Repeat("8", 64),
					SizeBytes:              4096,
					FileCount:              3,
					SeedNode:               "node-0",
					KernelKeys:             []string{key1},
				},
			},
		}

		collideCreate.Store(true)
		req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}
		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)

		var got workercore.ModelDeploymentForger
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
		rs := findForgerRoleStatus(&got, "decode")
		require.NotNil(t, rs)
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
		assert.Empty(t, rs.ActiveKernelArtifact, "foreign pre-existing ModelKernelArtifact must never be adopted")
		assert.Nil(t, rs.ActiveSandbox)
		assert.GreaterOrEqual(t, rs.ActiveGeneration, int64(2), "ArtifactNameConflict must advance ActiveGeneration past the collided name")
		require.Len(t, rs.Generations, 1)
		assert.Equal(t, workercore.ModelDeploymentForgerGenerationOutcomeFailed, rs.Generations[0].Outcome)
		assert.Equal(t, "ArtifactNameConflict", rs.Generations[0].Reason)

		var liveMD workercore.ModelDeployment
		require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(md), &liveMD))
		assert.Nil(t, liveMD.Spec.Roles[0].KernelArtifactRef, "foreign pre-existing ModelKernelArtifact must never be promoted onto target deployment")
	})
}

func TestModelDeploymentForger_UncommittedCanaryRollbackOnExitAndRecovery(t *testing.T) {
	now := time.Date(2026, 11, 27, 23, 15, 0, 0, time.UTC)

	exitCases := []struct {
		name         string
		prevArtifact string
		mutateExit   func(*workercore.ModelDeploymentForger)
	}{
		{
			name:         "Suspend rolls back uncommitted canary to previousKernelArtifact",
			prevArtifact: "qwen-decode-forger-decode-gen-1",
			mutateExit: func(f *workercore.ModelDeploymentForger) {
				f.Spec.Suspend = true
			},
		},
		{
			name:         "Suspend rolls back uncommitted canary to nil when previousKernelArtifact is empty",
			prevArtifact: "",
			mutateExit: func(f *workercore.ModelDeploymentForger) {
				f.Spec.Suspend = true
			},
		},
		{
			name:         "Shadow mode transition rolls back uncommitted canary to previousKernelArtifact",
			prevArtifact: "qwen-decode-forger-decode-gen-1",
			mutateExit: func(f *workercore.ModelDeploymentForger) {
				f.Spec.Mode = workercore.ModelDeploymentForgerModeShadow
			},
		},
		{
			name:         "Shadow mode transition rolls back uncommitted canary to nil when previousKernelArtifact is empty",
			prevArtifact: "",
			mutateExit: func(f *workercore.ModelDeploymentForger) {
				f.Spec.Mode = workercore.ModelDeploymentForgerModeShadow
			},
		},
		{
			name:         "ObserveOnly mode transition rolls back uncommitted canary to previousKernelArtifact",
			prevArtifact: "qwen-decode-forger-decode-gen-1",
			mutateExit: func(f *workercore.ModelDeploymentForger) {
				f.Spec.Mode = workercore.ModelDeploymentForgerModeObserveOnly
			},
		},
	}

	for _, tc := range exitCases {
		t.Run(tc.name, func(t *testing.T) {
			canaryName := "qwen-decode-forger-decode-gen-2"
			bindRaw, err := json.Marshal(workercore.ModelDeploymentForgerBinding{
				ForgerName: "qwen-decode-forger",
				ForgerUID:  "mdf-uid-1",
				Term:       1,
			})
			require.NoError(t, err)
			decRaw, err := json.Marshal(workercore.ModelDeploymentForgerDecision{
				DecisionID:      formatForgerDecisionID("mdf-uid-1", 1, 1, now.Add(-20*time.Second)),
				Term:            1,
				KernelArtifacts: map[string]string{"decode": canaryName},
			})
			require.NoError(t, err)

			md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
				d.Spec.Roles[0].Replicas = 2
				d.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: canaryName}
				d.Annotations = map[string]string{
					workercore.ModelDeploymentForgerBindingAnnotationKey:  string(bindRaw),
					workercore.ModelDeploymentForgerDecisionAnnotationKey: string(decRaw),
				}
			})

			var gens []workercore.ModelDeploymentForgerGenerationStatus
			if tc.prevArtifact != "" {
				fin := meta.NewTime(now.Add(-700 * time.Second))
				gens = append(gens, workercore.ModelDeploymentForgerGenerationStatus{
					Generation:   1,
					ArtifactName: tc.prevArtifact,
					Outcome:      workercore.ModelDeploymentForgerGenerationOutcomePromoted,
					FinishedAt:   &fin,
				})
			}

			mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
				f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
				f.Generation = 2
				f.Status.ObservedGeneration = 1
				f.Status.Binding = &workercore.ModelDeploymentForgerBindingStatus{
					TargetUID:  string(md.UID),
					TargetName: md.Name,
					Term:       1,
				}
				f.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
					Name:                   "decode",
					Phase:                  workercore.ModelDeploymentForgerRolePhasePromoting,
					ActiveGeneration:       2,
					ActiveKernelArtifact:   canaryName,
					PreviousKernelArtifact: tc.prevArtifact,
					Generations:            gens,
				}}
				tc.mutateExit(f)
			})

			var failRollback atomic.Bool
			baseCli := newForgerTestFakeClient(md, mdf)
			cli := interceptor.NewClient(baseCli.(ctrlcli.WithWatch), interceptor.Funcs{
				Update: func(ctx context.Context, c ctrlcli.WithWatch, obj ctrlcli.Object, opts ...ctrlcli.UpdateOption) error {
					if _, isMD := obj.(*workercore.ModelDeployment); isMD && failRollback.Load() {
						return kerrors.NewConflict(workercore.Resource("modeldeployments"), obj.GetName(), errors.New("simulated rollback conflict"))
					}
					return c.Update(ctx, obj, opts...)
				},
			})

			r := &ModelDeploymentForgerReconciler{
				Client:        cli,
				APIReader:     cli,
				Recorder:      ctrlrecord.NewFakeRecorder(32),
				Now:           func() time.Time { return now },
				OperatorImage: "gpustack/gpustack-operator:test",
			}
			req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}

			// When rollback update fails, keep forger-binding and previousKernelArtifact intact.
			failRollback.Store(true)
			_, err = r.Reconcile(context.Background(), req)
			require.Error(t, err)

			var liveMD workercore.ModelDeployment
			require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(md), &liveMD))
			assert.NotEmpty(t, liveMD.Annotations[workercore.ModelDeploymentForgerBindingAnnotationKey])
			require.NotNil(t, liveMD.Spec.Roles[0].KernelArtifactRef)
			assert.Equal(t, canaryName, liveMD.Spec.Roles[0].KernelArtifactRef.Name)

			var liveMDF workercore.ModelDeploymentForger
			require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &liveMDF))
			rs := findForgerRoleStatus(&liveMDF, "decode")
			require.NotNil(t, rs)
			assert.Equal(t, tc.prevArtifact, rs.PreviousKernelArtifact)

			// Once rollback succeeds, target reverts to previousKernelArtifact and binding is released.
			failRollback.Store(false)
			_, err = r.Reconcile(context.Background(), req)
			require.NoError(t, err)

			require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(md), &liveMD))
			if tc.prevArtifact == "" {
				assert.Empty(t, liveMD.Annotations[workercore.ModelDeploymentForgerBindingAnnotationKey])
				assert.Nil(t, liveMD.Spec.Roles[0].KernelArtifactRef)
			} else {
				assert.NotEmpty(t, liveMD.Annotations[workercore.ModelDeploymentForgerBindingAnnotationKey],
					"passive engine-plugin binding must stay intact while target mounts promoted previousKernelArtifact")
				require.NotNil(t, liveMD.Spec.Roles[0].KernelArtifactRef)
				assert.Equal(t, tc.prevArtifact, liveMD.Spec.Roles[0].KernelArtifactRef.Name)
			}

			require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &liveMDF))
			rs = findForgerRoleStatus(&liveMDF, "decode")
			require.NotNil(t, rs)
			assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
			assert.Equal(t, tc.prevArtifact, rs.ActiveKernelArtifact)
			assert.Empty(t, rs.PreviousKernelArtifact)
		})
	}

	t.Run("recoverDecision re-enters Promoting when ActiveKernelArtifact equals uncommitted canary", func(t *testing.T) {
		prevName := "qwen-decode-forger-decode-gen-1"
		canaryName := "qwen-decode-forger-decode-gen-2"
		promotedAt := now.Add(-30 * time.Second)
		bindRaw, err := json.Marshal(workercore.ModelDeploymentForgerBinding{
			ForgerName: "qwen-decode-forger",
			ForgerUID:  "mdf-uid-1",
			Term:       1,
		})
		require.NoError(t, err)
		decRaw, err := json.Marshal(workercore.ModelDeploymentForgerDecision{
			DecisionID:      formatForgerDecisionID("mdf-uid-1", 1, 1, promotedAt),
			Term:            1,
			KernelArtifacts: map[string]string{"decode": canaryName},
		})
		require.NoError(t, err)

		md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
			d.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: canaryName}
			d.Annotations = map[string]string{
				workercore.ModelDeploymentForgerBindingAnnotationKey:  string(bindRaw),
				workercore.ModelDeploymentForgerDecisionAnnotationKey: string(decRaw),
			}
		})
		mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
			f.Spec.Mode = workercore.ModelDeploymentForgerModeActive
			f.Spec.Suspend = false
			f.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
				Name:                   "decode",
				Phase:                  workercore.ModelDeploymentForgerRolePhaseIdle,
				ActiveGeneration:       2,
				ActiveKernelArtifact:   canaryName,
				PreviousKernelArtifact: prevName,
				Generations: []workercore.ModelDeploymentForgerGenerationStatus{{
					Generation:   1,
					ArtifactName: prevName,
					Outcome:      workercore.ModelDeploymentForgerGenerationOutcomePromoted,
				}},
			}}
		})

		r := &ModelDeploymentForgerReconciler{Now: func() time.Time { return now }}
		r.recoverDecision(context.Background(), mdf, md)

		rs := findForgerRoleStatus(mdf, "decode")
		require.NotNil(t, rs)
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhasePromoting, rs.Phase)
		assert.Equal(t, canaryName, rs.ActiveKernelArtifact)
		assert.Equal(t, prevName, rs.PreviousKernelArtifact)
		tracked, ok := r.loadPromotion(mdf.UID, "decode")
		require.True(t, ok)
		assert.Equal(t, promotedAt, tracked.StartedAt)
	})
}

func TestModelDeploymentForger_QuarantineScopedByForgerRoleAndRunner(t *testing.T) {
	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	now := time.Date(2026, 11, 27, 23, 30, 0, 0, time.UTC)

	payload := &runtimecontrol.ProbePayload{
		SchemaVersion: modelforger.FlashInferTraceSchemaVersion,
		Engine:        "vLLM",
		EngineVersion: "0.19.0",
		Manufacturer:  nodefeature.ManufacturerNVIDIA,
		Architecture:  "sm_90a",
		Bottlenecks: []runtimecontrol.ProbeBottleneck{{
			LocalKernelKey:      key1,
			OpFamily:            modelkernelkey.OpFamilyRMSNorm,
			GPUTimeUs:           240,
			GPUTimeSharePercent: 25,
			CallCount:           8,
		}},
	}

	t.Run("quarantined artifact from sibling forger or sibling role does not block key forging", func(t *testing.T) {
		node0 := newForgerTestNode("node-0")
		mdB := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
			d.Name = "qwen-b"
			d.UID = "md-qwen-b-uid"
			prefillRole := d.Spec.Roles[0].DeepCopy()
			prefillRole.Name = "prefill"
			prefillRole.Kind = workercore.ModelDeploymentRoleKindPrefill
			prefillRole.Replicas = 1
			decodeRole := d.Spec.Roles[0].DeepCopy()
			decodeRole.Name = "decode"
			decodeRole.Kind = workercore.ModelDeploymentRoleKindDecode
			decodeRole.Replicas = 1
			d.Spec.Roles = []workercore.ModelDeploymentRole{*prefillRole, *decodeRole}
		})
		mdfB := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
			f.Name = "qwen-b-forger"
			f.UID = "mdf-uid-b"
			f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
			f.Spec.TargetRef.Name = mdB.Name
			f.Spec.Mode = workercore.ModelDeploymentForgerModeShadow
			f.Spec.Probe.MinActiveRequests = ptr.To[int32](0)
			f.Spec.Roles = []workercore.ModelDeploymentForgerRoleSpec{
				{Name: "prefill", MaxKernelsPerGeneration: 4, MinSpeedupRatio: "1.05"},
				{Name: "decode", MaxKernelsPerGeneration: 4, MinSpeedupRatio: "1.05"},
			}
		})

		quarantinedOtherForger := newNodeStoreKernelArtifact("qwen-a-forger-decode-gen-1", mdB.Namespace, "1", "2", func(k *workercore.ModelKernelArtifact) {
			k.Labels = map[string]string{
				modelforger.SandboxLabelName:     "model-deployment-forger",
				modelforger.SandboxLabelInstance: "qwen-a-forger",
				modelforger.SandboxLabelRole:     "decode",
			}
			k.Spec.Compatibility.KernelKeys = []string{key1}
			k.Spec.Source.NodeStore.ForgerRef = workercore.ModelKernelArtifactForgerReference{
				Name: "qwen-a-forger",
				UID:  "mdf-uid-a",
			}
			k.Status.Quarantined = true
			k.Status.QuarantineReason = "UnsupportedKernelArtifact"
		})
		quarantinedSiblingRole := newNodeStoreKernelArtifact("qwen-b-forger-prefill-gen-1", mdB.Namespace, "3", "4", func(k *workercore.ModelKernelArtifact) {
			k.Labels = map[string]string{
				modelforger.SandboxLabelName:     "model-deployment-forger",
				modelforger.SandboxLabelInstance: mdfB.Name,
				modelforger.SandboxLabelRole:     "prefill",
			}
			k.Spec.Compatibility.KernelKeys = []string{key1}
			k.Spec.Source.NodeStore.ForgerRef = workercore.ModelKernelArtifactForgerReference{
				Name: mdfB.Name,
				UID:  string(mdfB.UID),
			}
			k.Status.Quarantined = true
			k.Status.QuarantineReason = "RolloutTimeout"
		})

		prefillPod := &core.Pod{
			ObjectMeta: meta.ObjectMeta{
				Namespace: mdB.Namespace,
				Name:      "qwen-b-prefill-0",
				UID:       "pod-prefill-0",
				Labels: map[string]string{
					modelDeploymentLabelKeyName:        modelDeploymentLabelValueName,
					modelDeploymentLabelKeyInstance:    mdB.Name,
					modelDeploymentLabelKeyComponent:   "prefill",
					modelDeploymentReplicaOrdinalLabel: "0",
				},
			},
			Spec: core.PodSpec{NodeName: "node-0", Containers: []core.Container{{Name: modelDeploymentMainContainerName}}},
		}
		decodePod := &core.Pod{
			ObjectMeta: meta.ObjectMeta{
				Namespace: mdB.Namespace,
				Name:      "qwen-b-decode-0",
				UID:       "pod-decode-0",
				Labels: map[string]string{
					modelDeploymentLabelKeyName:        modelDeploymentLabelValueName,
					modelDeploymentLabelKeyInstance:    mdB.Name,
					modelDeploymentLabelKeyComponent:   "decode",
					modelDeploymentReplicaOrdinalLabel: "0",
				},
			},
			Spec: core.PodSpec{NodeName: "node-0", Containers: []core.Container{{Name: modelDeploymentMainContainerName}}},
		}

		cli := newForgerTestFakeClient(node0, mdB, mdfB, quarantinedOtherForger, quarantinedSiblingRole, prefillPod, decodePod)
		markServingPodReadyEligible(t, cli, prefillPod, "node-0", "10.0.0.21", 8000)
		markServingPodReadyEligible(t, cli, decodePod, "node-0", "10.0.0.22", 8000)

		r := &ModelDeploymentForgerReconciler{
			Client:        cli,
			APIReader:     cli,
			Recorder:      ctrlrecord.NewFakeRecorder(32),
			Now:           func() time.Time { return now },
			OperatorImage: "gpustack/gpustack-operator:test",
			ProbeClient: &stubProbeClient{
				readyResp: &runtimecontrol.ReadyResponse{Ready: true, BootID: "b1"},
				startResp: &runtimecontrol.ProbeResponse{State: runtimecontrol.ProbeStateCompleted, BootID: "b1", Payload: payload},
			},
		}
		req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdfB)}
		_, err := r.Reconcile(context.Background(), req)
		require.NoError(t, err)

		var got workercore.ModelDeploymentForger
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
		prefillRS := findForgerRoleStatus(&got, "prefill")
		require.NotNil(t, prefillRS)
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, prefillRS.Phase)
		require.Len(t, prefillRS.Generations, 1)
		assert.Equal(t, workercore.ModelDeploymentForgerGenerationOutcomeSkipped, prefillRS.Generations[0].Outcome)

		decodeRS := findForgerRoleStatus(&got, "decode")
		require.NotNil(t, decodeRS)
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseForging, decodeRS.Phase)
		assert.NotNil(t, decodeRS.ActiveSandbox)
	})

	t.Run("updating sandbox runnerImage allows re-forging previously quarantined key while same runner suppresses retry", func(t *testing.T) {
		curNow := now
		node0 := newForgerTestNode("node-0")
		md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
			d.Spec.Roles[0].Replicas = 1
		})
		mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
			f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
			f.Spec.Mode = workercore.ModelDeploymentForgerModeActive
			f.Spec.Probe.MinActiveRequests = ptr.To[int32](0)
			f.Spec.Sandbox.RunnerMode = workercore.ModelDeploymentForgerRunnerModeExternal
			f.Spec.Sandbox.Runner = &workercore.ModelDeploymentForgerSandboxRunner{
				Image: "registry.local/forge-runner:v1",
			}
		})
		cm, _, err := modelforger.BuildInputConfigMap(modelforger.InputConfigMapSpec{
			Forger:     mdf,
			Name:       "qwen-decode-forger-decode-gen-1-aaaa1111-input",
			RoleName:   "decode",
			Generation: 1,
			Request: modelforger.ForgeRequest{
				SchemaVersion:    modelforger.ForgeRequestSchemaVersion,
				Engine:           "vLLM",
				EngineVersion:    "0.19.0",
				Manufacturer:     nodefeature.ManufacturerNVIDIA,
				Architecture:     "sm_90a",
				TargetKernelKeys: []string{key1},
				MinSpeedupRatio:  1.05,
				Atol:             1e-2,
				Rtol:             1e-2,
			},
		})
		require.NoError(t, err)
		started := meta.NewTime(curNow.Add(-10 * time.Second))
		sbPod := &core.Pod{
			ObjectMeta: meta.ObjectMeta{
				Namespace: md.Namespace,
				Name:      "qwen-decode-forger-decode-gen-1-aaaa1111-sandbox",
				UID:       "sb-fp-uid-1",
			},
			Spec: core.PodSpec{NodeName: "node-0"},
		}
		mdf.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
			Name:             "decode",
			Phase:            workercore.ModelDeploymentForgerRolePhasePublishing,
			ActiveGeneration: 1,
			ActiveSandbox: &workercore.ModelDeploymentForgerSandboxStatus{
				PodName:       sbPod.Name,
				PodUID:        string(sbPod.UID),
				NodeName:      "node-0",
				ConfigMapName: cm.Name,
				StartedAt:     &started,
			},
		}}

		leaderPod := &core.Pod{
			ObjectMeta: meta.ObjectMeta{
				Namespace: md.Namespace,
				Name:      "qwen-pd-decode-0",
				UID:       "leader-fp-uid",
				Labels: map[string]string{
					modelDeploymentLabelKeyName:        modelDeploymentLabelValueName,
					modelDeploymentLabelKeyInstance:    md.Name,
					modelDeploymentLabelKeyComponent:   "decode",
					modelDeploymentReplicaOrdinalLabel: "0",
				},
			},
			Spec: core.PodSpec{NodeName: "node-0", Containers: []core.Container{{Name: modelDeploymentMainContainerName}}},
		}

		cli := newForgerTestFakeClient(node0, md, mdf, cm, sbPod, leaderPod)
		markServingPodReadyEligible(t, cli, leaderPod, "node-0", "10.0.0.10", 8000)

		r := &ModelDeploymentForgerReconciler{
			Client:        cli,
			APIReader:     cli,
			Recorder:      ctrlrecord.NewFakeRecorder(32),
			Now:           func() time.Time { return curNow },
			OperatorImage: "gpustack/gpustack-operator:test",
			ProbeClient: &stubProbeClient{
				readyResp: &runtimecontrol.ReadyResponse{Ready: true, BootID: "b1"},
				startResp: &runtimecontrol.ProbeResponse{State: runtimecontrol.ProbeStateCompleted, BootID: "b1", Payload: payload},
			},
			ResolveSeedEndpoint: func(context.Context, string) (string, int, error) {
				return "10.0.0.50", 10250, nil
			},
			IngestClient: &stubIngestClient{
				resp: &modelstore.IngestTreeResponse{
					ManifestDigest:         "sha256:" + strings.Repeat("5", 64),
					DispatchManifestDigest: "sha256:" + strings.Repeat("6", 64),
					SizeBytes:              4096,
					FileCount:              3,
					SeedNode:               "node-0",
					KernelKeys:             []string{key1},
				},
			},
		}
		req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}

		// Publish gen-1 and confirm runner-fingerprint annotation is stamped.
		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)

		mkaKey := types.NamespacedName{Namespace: md.Namespace, Name: "qwen-decode-forger-decode-gen-1"}
		var createdMKA workercore.ModelKernelArtifact
		require.NoError(t, cli.Get(context.Background(), mkaKey, &createdMKA))
		assert.Len(t, createdMKA.Annotations["forger.gpustack.ai/runner-fingerprint"], 16)

		// Quarantine gen-1 and reset role to Idle past cooldown.
		createdMKA.Status.Quarantined = true
		createdMKA.Status.QuarantineReason = "UnsupportedKernelArtifact"
		require.NoError(t, cli.Status().Update(context.Background(), &createdMKA))

		var liveMDF workercore.ModelDeploymentForger
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &liveMDF))
		liveMDF.Status.Roles[0].Phase = workercore.ModelDeploymentForgerRolePhaseIdle
		require.NoError(t, cli.Status().Update(context.Background(), &liveMDF))

		// Same runnerImage v1 -> suppresses retry of quarantined key1.
		curNow = curNow.Add(700 * time.Second)
		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &liveMDF))
		rs := findForgerRoleStatus(&liveMDF, "decode")
		require.NotNil(t, rs)
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
		require.Len(t, rs.Generations, 1)
		assert.Equal(t, workercore.ModelDeploymentForgerGenerationOutcomeSkipped, rs.Generations[0].Outcome)

		// Update runner.image to v2 -> fingerprint changes, allowing key1 to be re-forged!
		liveMDF.Spec.Sandbox.Runner = &workercore.ModelDeploymentForgerSandboxRunner{
			Image: "registry.local/forge-runner:v2",
		}
		liveMDF.Generation++
		require.NoError(t, cli.Update(context.Background(), &liveMDF))

		curNow = curNow.Add(700 * time.Second)
		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &liveMDF))
		rs = findForgerRoleStatus(&liveMDF, "decode")
		require.NotNil(t, rs)
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseForging, rs.Phase)
		assert.NotNil(t, rs.ActiveSandbox)
	})
}

func TestModelDeploymentForger_MultiRolePromotionDeadlines(t *testing.T) {
	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	t0 := time.Date(2026, 11, 27, 23, 45, 0, 0, time.UTC)

	newTwoRoleDeployment := func() *workercore.ModelDeployment {
		return newForgerTestDeployment(func(d *workercore.ModelDeployment) {
			prefillRole := d.Spec.Roles[0].DeepCopy()
			prefillRole.Name = "prefill"
			prefillRole.Kind = workercore.ModelDeploymentRoleKindPrefill
			prefillRole.Replicas = 1
			decodeRole := d.Spec.Roles[0].DeepCopy()
			decodeRole.Name = "decode"
			decodeRole.Kind = workercore.ModelDeploymentRoleKindDecode
			decodeRole.Replicas = 1
			d.Spec.Roles = []workercore.ModelDeploymentRole{*prefillRole, *decodeRole}
		})
	}

	t.Run("committing decode at t=550s preserves prefill t=0 start timestamp across controller restart", func(t *testing.T) {
		curNow := t0
		md := newTwoRoleDeployment()
		prefillMKA := newNodeStoreKernelArtifact("qwen-decode-forger-prefill-gen-1", md.Namespace, "1", "2", func(k *workercore.ModelKernelArtifact) {
			k.Spec.Compatibility.KernelKeys = []string{key1}
			k.Spec.Source.NodeStore.ForgerRef = workercore.ModelKernelArtifactForgerReference{
				Name: "qwen-decode-forger",
				UID:  "mdf-uid-1",
			}
		})
		decodeMKA := newNodeStoreKernelArtifact("qwen-decode-forger-decode-gen-1", md.Namespace, "3", "4", func(k *workercore.ModelKernelArtifact) {
			k.Spec.Compatibility.KernelKeys = []string{key1}
			k.Spec.Source.NodeStore.ForgerRef = workercore.ModelKernelArtifactForgerReference{
				Name: "qwen-decode-forger",
				UID:  "mdf-uid-1",
			}
		})
		fin := meta.NewTime(t0.Add(-60 * time.Second))
		mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
			f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
			f.Spec.Mode = workercore.ModelDeploymentForgerModeActive
			f.Spec.Rollout.FailureTimeoutSeconds = 600
			f.Spec.Roles = []workercore.ModelDeploymentForgerRoleSpec{
				{Name: "prefill", MaxKernelsPerGeneration: 4, MinSpeedupRatio: "1.05"},
				{Name: "decode", MaxKernelsPerGeneration: 4, MinSpeedupRatio: "1.05"},
			}
			f.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{
				{
					Name:             "prefill",
					Phase:            workercore.ModelDeploymentForgerRolePhasePublishing,
					ActiveGeneration: 1,
				},
				{
					Name:             "decode",
					Phase:            workercore.ModelDeploymentForgerRolePhaseIdle,
					ActiveGeneration: 1,
					Generations: []workercore.ModelDeploymentForgerGenerationStatus{{
						Generation: 1,
						Outcome:    workercore.ModelDeploymentForgerGenerationOutcomeSkipped,
						FinishedAt: &fin,
					}},
				},
			}
		})

		cli := newForgerTestFakeClient(md, mdf, prefillMKA, decodeMKA)
		rec1 := &ModelDeploymentForgerReconciler{
			Client:    cli,
			APIReader: cli,
			Recorder:  ctrlrecord.NewFakeRecorder(32),
			Now:       func() time.Time { return curNow },
		}
		req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}

		// At t = 0: prefill promotes onto md.
		_, err := rec1.Reconcile(context.Background(), req)
		require.NoError(t, err)

		// At t = 550s: decode promotes onto md while prefill is still waiting for canary readiness.
		curNow = t0.Add(550 * time.Second)
		var liveMDF workercore.ModelDeploymentForger
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &liveMDF))
		for i := range liveMDF.Status.Roles {
			if liveMDF.Status.Roles[i].Name == "decode" {
				liveMDF.Status.Roles[i].Phase = workercore.ModelDeploymentForgerRolePhasePublishing
				liveMDF.Status.Roles[i].Generations = nil
			}
		}
		require.NoError(t, cli.Status().Update(context.Background(), &liveMDF))

		_, err = rec1.Reconcile(context.Background(), req)
		require.NoError(t, err)

		// At t = 560s: controller restarts (empty in-memory promotions), then ticks at t = 600s.
		curNow = t0.Add(560 * time.Second)
		restarted := &ModelDeploymentForgerReconciler{
			Client:    cli,
			APIReader: cli,
			Recorder:  ctrlrecord.NewFakeRecorder(32),
			Now:       func() time.Time { return curNow },
		}
		_, err = restarted.Reconcile(context.Background(), req)
		require.NoError(t, err)

		curNow = t0.Add(600 * time.Second)
		_, err = restarted.Reconcile(context.Background(), req)
		require.NoError(t, err)

		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &liveMDF))
		prefillRS := findForgerRoleStatus(&liveMDF, "prefill")
		require.NotNil(t, prefillRS)
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, prefillRS.Phase)
		require.Len(t, prefillRS.Generations, 1)
		assert.Equal(t, workercore.ModelDeploymentForgerGenerationOutcomeRolledBack, prefillRS.Generations[0].Outcome)
		assert.Equal(t, "RolloutTimeout", prefillRS.Generations[0].Reason)

		decodeRS := findForgerRoleStatus(&liveMDF, "decode")
		require.NotNil(t, decodeRS)
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhasePromoting, decodeRS.Phase,
			"decode promoted at t=550s must still have 550s remaining at t=600s")

		var gotDecodeMKA workercore.ModelKernelArtifact
		require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(decodeMKA), &gotDecodeMKA))
		assert.False(t, gotDecodeMKA.Status.Quarantined)
	})

	t.Run("promoting decode at t=1200s after prefill promoted at t=0 does not adopt t=0", func(t *testing.T) {
		curNow := t0.Add(1200 * time.Second)
		prefillMKA := newNodeStoreKernelArtifact("qwen-decode-forger-prefill-gen-1", "team-a", "5", "6", func(k *workercore.ModelKernelArtifact) {
			k.Spec.Compatibility.KernelKeys = []string{key1}
			k.Spec.Source.NodeStore.ForgerRef = workercore.ModelKernelArtifactForgerReference{
				Name: "qwen-decode-forger",
				UID:  "mdf-uid-1",
			}
		})
		decodeMKA := newNodeStoreKernelArtifact("qwen-decode-forger-decode-gen-1", "team-a", "7", "8", func(k *workercore.ModelKernelArtifact) {
			k.Spec.Compatibility.KernelKeys = []string{key1}
			k.Spec.Source.NodeStore.ForgerRef = workercore.ModelKernelArtifactForgerReference{
				Name: "qwen-decode-forger",
				UID:  "mdf-uid-1",
			}
			k.Status.Resolved.ResolvedTime = meta.NewTime(curNow)
		})

		bindRaw, err := json.Marshal(workercore.ModelDeploymentForgerBinding{
			ForgerName: "qwen-decode-forger",
			ForgerUID:  "mdf-uid-1",
			Term:       1,
		})
		require.NoError(t, err)
		decRaw, err := json.Marshal(workercore.ModelDeploymentForgerDecision{
			DecisionID:      formatForgerDecisionID("mdf-uid-1", 1, 1, t0),
			Term:            1,
			KernelArtifacts: map[string]string{"prefill": prefillMKA.Name, "decode": ""},
		})
		require.NoError(t, err)

		md := newTwoRoleDeployment()
		md.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: prefillMKA.Name}
		md.Spec.Roles[1].KernelArtifactRef = &core.LocalObjectReference{Name: decodeMKA.Name}
		md.Annotations = map[string]string{
			workercore.ModelDeploymentForgerBindingAnnotationKey:  string(bindRaw),
			workercore.ModelDeploymentForgerDecisionAnnotationKey: string(decRaw),
		}

		fin := meta.NewTime(t0.Add(30 * time.Second))
		mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
			f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
			f.Spec.Mode = workercore.ModelDeploymentForgerModeActive
			f.Spec.Rollout.FailureTimeoutSeconds = 600
			f.Spec.Roles = []workercore.ModelDeploymentForgerRoleSpec{
				{Name: "prefill", MaxKernelsPerGeneration: 4, MinSpeedupRatio: "1.05"},
				{Name: "decode", MaxKernelsPerGeneration: 4, MinSpeedupRatio: "1.05"},
			}
			f.Status.Binding = &workercore.ModelDeploymentForgerBindingStatus{
				TargetUID:  string(md.UID),
				TargetName: md.Name,
				Term:       1,
			}
			f.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{
				{
					Name:                 "prefill",
					Phase:                workercore.ModelDeploymentForgerRolePhaseIdle,
					ActiveGeneration:     1,
					ActiveKernelArtifact: prefillMKA.Name,
					Generations: []workercore.ModelDeploymentForgerGenerationStatus{{
						Generation:   1,
						ArtifactName: prefillMKA.Name,
						Outcome:      workercore.ModelDeploymentForgerGenerationOutcomePromoted,
						FinishedAt:   &fin,
					}},
				},
				{
					Name:                 "decode",
					Phase:                workercore.ModelDeploymentForgerRolePhasePromoting,
					ActiveGeneration:     1,
					ActiveKernelArtifact: decodeMKA.Name,
				},
			}
		})

		cli := newForgerTestFakeClient(md, mdf, prefillMKA, decodeMKA)
		r := &ModelDeploymentForgerReconciler{
			Client:    cli,
			APIReader: cli,
			Recorder:  ctrlrecord.NewFakeRecorder(32),
			Now:       func() time.Time { return curNow },
		}
		req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}
		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)

		var gotMDF workercore.ModelDeploymentForger
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &gotMDF))
		decodeRS := findForgerRoleStatus(&gotMDF, "decode")
		require.NotNil(t, decodeRS)
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhasePromoting, decodeRS.Phase,
			"decode promoted at t=1200s must not adopt prefill t=0 decision timestamp and falsely roll back")

		var gotDecodeMKA workercore.ModelKernelArtifact
		require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(decodeMKA), &gotDecodeMKA))
		assert.False(t, gotDecodeMKA.Status.Quarantined)
	})
}

func TestModelDeploymentForger_SafeLabelsAndPromotionAdmissionRejection(t *testing.T) {
	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	now := time.Date(2026, 11, 27, 23, 55, 0, 0, time.UTC)

	t.Run("SafeLabelValue is used consistently across artifact labels, sandbox selectors, and pod watch mapping", func(t *testing.T) {
		longForgerName := "qwen-extremely-long-model-deployment-forger-instance-name-over-sixtythree"
		rawRoleName := "prefill/v1"
		safeForger := modelforger.SafeLabelValue(longForgerName)
		safeRole := modelforger.SafeLabelValue(rawRoleName)
		require.NotEqual(t, longForgerName, safeForger)
		require.NotEqual(t, rawRoleName, safeRole)

		node0 := newForgerTestNode("node-0")
		md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
			d.Spec.Roles[0].Name = rawRoleName
			d.Spec.Roles[0].Replicas = 1
		})
		mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
			f.Name = longForgerName
			f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
			f.Spec.Mode = workercore.ModelDeploymentForgerModeShadow
			f.Spec.Roles = []workercore.ModelDeploymentForgerRoleSpec{
				{Name: rawRoleName, MaxKernelsPerGeneration: 4, MinSpeedupRatio: "1.05"},
			}
		})

		cm, items, err := modelforger.BuildInputConfigMap(modelforger.InputConfigMapSpec{
			Forger:     mdf,
			Name:       "safe-label-gen-1-input",
			RoleName:   rawRoleName,
			Generation: 1,
			Request: modelforger.ForgeRequest{
				SchemaVersion:    modelforger.ForgeRequestSchemaVersion,
				Engine:           "vLLM",
				EngineVersion:    "0.19.0",
				Manufacturer:     nodefeature.ManufacturerNVIDIA,
				Architecture:     "sm_90a",
				TargetKernelKeys: []string{key1},
				MinSpeedupRatio:  1.05,
				Atol:             1e-2,
				Rtol:             1e-2,
			},
		})
		require.NoError(t, err)

		hw := modelkernelkey.NodeHardware{
			Manufacturer:   nodefeature.ManufacturerNVIDIA,
			Arch:           "sm_90a",
			SelectorLabels: map[string]string{"gpu": "h20"},
		}
		sbPod, err := modelforger.BuildSandboxPod(modelforger.SandboxPodSpec{
			Forger:              mdf,
			Name:                "safe-label-gen-1-sandbox",
			RoleName:            rawRoleName,
			Generation:          1,
			InputConfigMapName:  cm.Name,
			InputConfigMapItems: items,
			EntranceQueue:       "default-queue",
			Manufacturer:        nodefeature.ManufacturerNVIDIA,
			Hardware:            hw,
			OperatorImage:       "gpustack/gpustack-operator:test",
			SandboxSpec:         workercore.ModelDeploymentForgerSandboxSpec{RunnerMode: workercore.ModelDeploymentForgerRunnerModeMock},
		})
		require.NoError(t, err)
		sbPod.UID = "sb-safe-uid-1"
		sbPod.Spec.NodeName = "node-0"

		orphanCM := cm.DeepCopy()
		orphanCM.Name = "safe-label-orphan-input"
		orphanPod := sbPod.DeepCopy()
		orphanPod.Name = "safe-label-orphan-sandbox"
		orphanPod.UID = "sb-orphan-uid"

		started := meta.NewTime(now.Add(-10 * time.Second))
		mdf.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
			Name:             rawRoleName,
			Phase:            workercore.ModelDeploymentForgerRolePhasePublishing,
			ActiveGeneration: 1,
			ActiveSandbox: &workercore.ModelDeploymentForgerSandboxStatus{
				PodName:       sbPod.Name,
				PodUID:        string(sbPod.UID),
				NodeName:      "node-0",
				ConfigMapName: cm.Name,
				StartedAt:     &started,
			},
		}}

		cli := newForgerTestFakeClient(node0, md, mdf, cm, sbPod, orphanCM, orphanPod)
		r := &ModelDeploymentForgerReconciler{
			Client:        cli,
			APIReader:     cli,
			Recorder:      ctrlrecord.NewFakeRecorder(32),
			Now:           func() time.Time { return now },
			OperatorImage: "gpustack/gpustack-operator:test",
			ResolveSeedEndpoint: func(context.Context, string) (string, int, error) {
				return "10.0.0.50", 10250, nil
			},
			IngestClient: &stubIngestClient{
				resp: &modelstore.IngestTreeResponse{
					ManifestDigest:         "sha256:" + strings.Repeat("a", 64),
					DispatchManifestDigest: "sha256:" + strings.Repeat("b", 64),
					SizeBytes:              4096,
					FileCount:              3,
					SeedNode:               "node-0",
					KernelKeys:             []string{key1},
				},
			},
		}

		// Verify mapPod resolves hashed SandboxLabelInstance back to mdf.Name (with and without OwnerReferences).
		unownedPod := sbPod.DeepCopy()
		unownedPod.OwnerReferences = nil
		wantReqs := []ctrlreconcile.Request{{NamespacedName: types.NamespacedName{Namespace: mdf.Namespace, Name: mdf.Name}}}
		assert.Equal(t, wantReqs, r.mapPod(context.Background(), sbPod))
		assert.Equal(t, wantReqs, r.mapPod(context.Background(), unownedPod))

		// Publishing creates ModelKernelArtifact with SafeLabelValue labels.
		req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}
		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)

		artName := forgerArtifactName(mdf.Name, rawRoleName, 1)
		var gotMKA workercore.ModelKernelArtifact
		require.NoError(t, cli.Get(context.Background(), types.NamespacedName{Namespace: mdf.Namespace, Name: artName}, &gotMKA))
		assert.Equal(t, safeForger, gotMKA.Labels[modelforger.SandboxLabelInstance])
		assert.Equal(t, safeRole, gotMKA.Labels[modelforger.SandboxLabelRole])
		assert.Empty(t, kvalidation.IsValidLabelValue(gotMKA.Labels[modelforger.SandboxLabelInstance]))
		assert.Empty(t, kvalidation.IsValidLabelValue(gotMKA.Labels[modelforger.SandboxLabelRole]))

		// Idle sweeps orphan sandbox Pod and ConfigMap matching SafeLabelValue(roleName).
		var liveMDF workercore.ModelDeploymentForger
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &liveMDF))
		liveMDF.Status.Roles[0].Phase = workercore.ModelDeploymentForgerRolePhaseIdle
		require.NoError(t, cli.Status().Update(context.Background(), &liveMDF))

		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)
		assert.True(t, kerrors.IsNotFound(cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(orphanPod), &core.Pod{})))
		assert.True(t, kerrors.IsNotFound(cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(orphanCM), &core.ConfigMap{})))

		// cleanupAllForgerSandboxes on Suspend deletes sandboxes matching SafeLabelValue(mdf.Name).
		extraPod := &core.Pod{
			ObjectMeta: meta.ObjectMeta{
				Namespace: mdf.Namespace,
				Name:      "safe-label-suspend-sandbox",
				Labels: map[string]string{
					modelforger.SandboxLabelName:     "model-deployment-forger",
					modelforger.SandboxLabelInstance: safeForger,
				},
			},
		}
		require.NoError(t, cli.Create(context.Background(), extraPod))
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &liveMDF))
		liveMDF.Spec.Suspend = true
		liveMDF.Generation++
		require.NoError(t, cli.Update(context.Background(), &liveMDF))
		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)
		assert.True(t, kerrors.IsNotFound(cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(extraPod), &core.Pod{})))
	})

	t.Run("admission Invalid or Forbidden error on promotion commit marks generation Failed without wedging in Promoting", func(t *testing.T) {
		admissionErrs := []struct {
			name string
			err  error
		}{
			{
				name: "422 Invalid overlapping kernel volume mount",
				err: kerrors.NewInvalid(
					kschema.GroupKind{Group: workercore.GroupName, Kind: "ModelDeployment"},
					"qwen-pd",
					field.ErrorList{field.Invalid(
						field.NewPath("spec", "roles").Index(0).Child("additionalVolumes").Index(0).Child("mountPath"),
						"/var/lib/gpustack/kernels",
						"overlaps \"/var/lib/gpustack/kernels\"",
					)},
				),
			},
			{
				name: "403 Forbidden admission rejection",
				err: kerrors.NewForbidden(
					workercore.Resource("modeldeployments"),
					"qwen-pd",
					errors.New("kernelArtifactRef forbidden by policy"),
				),
			},
		}

		for _, tc := range admissionErrs {
			t.Run(tc.name, func(t *testing.T) {
				mka := newNodeStoreKernelArtifact("qwen-decode-forger-decode-gen-1", "team-a", "9", "a", func(k *workercore.ModelKernelArtifact) {
					k.Spec.Compatibility.KernelKeys = []string{key1}
					k.Spec.Source.NodeStore.ForgerRef = workercore.ModelKernelArtifactForgerReference{
						Name: "qwen-decode-forger",
						UID:  "mdf-uid-1",
					}
				})
				md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
					d.Spec.Roles[0].Replicas = 1
				})
				mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
					f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
					f.Spec.Mode = workercore.ModelDeploymentForgerModeActive
					f.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
						Name:             "decode",
						Phase:            workercore.ModelDeploymentForgerRolePhasePublishing,
						ActiveGeneration: 1,
					}}
				})

				baseCli := newForgerTestFakeClient(mka, md, mdf)
				cli := interceptor.NewClient(baseCli.(ctrlcli.WithWatch), interceptor.Funcs{
					Update: func(ctx context.Context, c ctrlcli.WithWatch, obj ctrlcli.Object, opts ...ctrlcli.UpdateOption) error {
						if updatedMD, isMD := obj.(*workercore.ModelDeployment); isMD &&
							len(updatedMD.Spec.Roles) > 0 && updatedMD.Spec.Roles[0].KernelArtifactRef != nil {
							return tc.err
						}
						return c.Update(ctx, obj, opts...)
					},
				})

				rec := ctrlrecord.NewFakeRecorder(16)
				r := &ModelDeploymentForgerReconciler{
					Client:    cli,
					APIReader: cli,
					Recorder:  rec,
					Now:       func() time.Time { return now },
				}
				req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}
				res, err := r.Reconcile(context.Background(), req)
				require.NoError(t, err, "admission rejection must not return an unbounded requeue error")
				assert.Equal(t, effectiveProbeCooldown(mdf), res.RequeueAfter)

				var got workercore.ModelDeploymentForger
				require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
				rs := findForgerRoleStatus(&got, "decode")
				require.NotNil(t, rs)
				assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
				assert.Empty(t, rs.ActiveKernelArtifact)
				assert.Empty(t, rs.PreviousKernelArtifact)
				require.Len(t, rs.Generations, 1)
				assert.Equal(t, workercore.ModelDeploymentForgerGenerationOutcomeFailed, rs.Generations[0].Outcome)

				readyCond := findForgerCondition(&got, workercore.ModelDeploymentForgerConditionTypeReady)
				require.NotNil(t, readyCond)
				assert.Equal(t, meta.ConditionFalse, readyCond.Status)
				assert.Equal(t, workercore.ModelDeploymentForgerReasonDegraded, readyCond.Reason)

				select {
				case ev := <-rec.Events:
					assert.Contains(t, ev, core.EventTypeWarning)
				default:
					t.Fatal("expected Warning event for rejected promotion")
				}
			})
		}
	})
}

func TestModelDeploymentForger_BindingAcquisitionAdmissionRejection(t *testing.T) {
	now := time.Date(2026, 11, 27, 23, 58, 0, 0, time.UTC)

	cases := []struct {
		name string
		err  error
	}{
		{
			name: "422 Invalid overlapping kernel volume during binding acquisition",
			err: kerrors.NewInvalid(
				kschema.GroupKind{Group: workercore.GroupName, Kind: "ModelDeployment"},
				"qwen-pd",
				field.ErrorList{field.Invalid(
					field.NewPath("spec", "roles").Index(0).Child("additionalVolumes").Index(0).Child("mountPath"),
					"/var/lib/gpustack/kernels",
					"overlaps \"/var/lib/gpustack/kernels\", where the bound ModelDeploymentForger promotes spec.roles[].kernelArtifactRef",
				)},
			),
		},
		{
			name: "403 Forbidden policy rejection during binding acquisition",
			err: kerrors.NewForbidden(
				workercore.Resource("modeldeployments"),
				"qwen-pd",
				errors.New("forger-binding update forbidden"),
			),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			md := newForgerTestDeployment()
			mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
				f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
				f.Spec.Mode = workercore.ModelDeploymentForgerModeActive
			})

			baseCli := newForgerTestFakeClient(md, mdf)
			cli := interceptor.NewClient(baseCli.(ctrlcli.WithWatch), interceptor.Funcs{
				Update: func(ctx context.Context, c ctrlcli.WithWatch, obj ctrlcli.Object, opts ...ctrlcli.UpdateOption) error {
					if updatedMD, isMD := obj.(*workercore.ModelDeployment); isMD &&
						updatedMD.Annotations[workercore.ModelDeploymentForgerBindingAnnotationKey] != "" {
						return tc.err
					}
					return c.Update(ctx, obj, opts...)
				},
			})

			rec := ctrlrecord.NewFakeRecorder(16)
			r := &ModelDeploymentForgerReconciler{
				Client:    cli,
				APIReader: cli,
				Recorder:  rec,
				Now:       func() time.Time { return now },
			}
			req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}
			res, err := r.Reconcile(context.Background(), req)
			require.NoError(t, err)
			assert.Equal(t, forgerIdleRetryInterval, res.RequeueAfter)

			var got workercore.ModelDeploymentForger
			require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
			assert.Equal(t, mdf.Generation, got.Status.ObservedGeneration)

			bound := findForgerCondition(&got, workercore.ModelDeploymentForgerConditionTypeBound)
			require.NotNil(t, bound)
			assert.Equal(t, meta.ConditionFalse, bound.Status)
			assert.Equal(t, workercore.ModelDeploymentForgerReasonInvalidBinding, bound.Reason)
			assert.Contains(t, bound.Message, tc.err.Error())

			active := findForgerCondition(&got, workercore.ModelDeploymentForgerConditionTypeActive)
			require.NotNil(t, active)
			assert.Equal(t, meta.ConditionFalse, active.Status)
			assert.Equal(t, workercore.ModelDeploymentForgerReasonInvalidBinding, active.Reason)

			blocked := findForgerCondition(&got, workercore.ModelDeploymentForgerConditionTypeBlocked)
			require.NotNil(t, blocked)
			assert.Equal(t, meta.ConditionFalse, blocked.Status)

			ready := findForgerCondition(&got, workercore.ModelDeploymentForgerConditionTypeReady)
			require.NotNil(t, ready)
			assert.Equal(t, meta.ConditionFalse, ready.Status)
			assert.Equal(t, workercore.ModelDeploymentForgerReasonDegraded, ready.Reason)
			assert.Contains(t, ready.Message, tc.err.Error())

			select {
			case ev := <-rec.Events:
				assert.Contains(t, ev, core.EventTypeWarning)
				assert.Contains(t, ev, workercore.ModelDeploymentForgerReasonInvalidBinding)
			default:
				t.Fatal("expected Warning event when binding acquisition is rejected")
			}
		})
	}
}

func TestModelDeploymentForger_DeletionRollsBackUncommittedPromotions(t *testing.T) {
	now := time.Date(2026, 11, 27, 23, 59, 0, 0, time.UTC)

	cases := []struct {
		name         string
		prevArtifact string
		wantRef      *core.LocalObjectReference
	}{
		{
			name:         "reverts to previous gen-1 artifact before releasing binding and finalizer",
			prevArtifact: "qwen-decode-forger-decode-gen-1",
			wantRef:      &core.LocalObjectReference{Name: "qwen-decode-forger-decode-gen-1"},
		},
		{
			name:         "clears kernelArtifactRef to stock kernels when previous artifact is empty",
			prevArtifact: "",
			wantRef:      nil,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const canaryArtifact = "qwen-decode-forger-decode-gen-2"
			bindRaw, err := json.Marshal(workercore.ModelDeploymentForgerBinding{
				ForgerName: "qwen-decode-forger",
				ForgerUID:  "mdf-uid-1",
				Term:       2,
			})
			require.NoError(t, err)
			decRaw, err := json.Marshal(forgerDecisionPayload{
				ModelDeploymentForgerDecision: workercore.ModelDeploymentForgerDecision{
					DecisionID:      formatForgerDecisionID("mdf-uid-1", 2, 1, now.Add(-30*time.Second)),
					Term:            2,
					KernelArtifacts: map[string]string{"decode": canaryArtifact},
				},
				RolePromotedAt: map[string]int64{"decode": now.Add(-30 * time.Second).UnixNano()},
			})
			require.NoError(t, err)

			md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
				d.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: canaryArtifact}
				d.Annotations = map[string]string{
					workercore.ModelDeploymentForgerBindingAnnotationKey:  string(bindRaw),
					workercore.ModelDeploymentForgerDecisionAnnotationKey: string(decRaw),
				}
			})
			mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
				f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
				f.Spec.Mode = workercore.ModelDeploymentForgerModeActive
				f.Status.Binding = &workercore.ModelDeploymentForgerBindingStatus{
					TargetUID:  string(md.UID),
					TargetName: md.Name,
					Term:       2,
				}
				f.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
					Name:                   "decode",
					Phase:                  workercore.ModelDeploymentForgerRolePhasePromoting,
					ActiveGeneration:       2,
					ActiveKernelArtifact:   canaryArtifact,
					PreviousKernelArtifact: tc.prevArtifact,
				}}
			})

			type mdMutation struct {
				ref        *core.LocalObjectReference
				hasBinding bool
			}
			var mutations []mdMutation

			baseCli := newForgerTestFakeClient(md, mdf)
			cli := interceptor.NewClient(baseCli.(ctrlcli.WithWatch), interceptor.Funcs{
				Update: func(ctx context.Context, c ctrlcli.WithWatch, obj ctrlcli.Object, opts ...ctrlcli.UpdateOption) error {
					if updatedMD, isMD := obj.(*workercore.ModelDeployment); isMD {
						var refCopy *core.LocalObjectReference
						if len(updatedMD.Spec.Roles) > 0 && updatedMD.Spec.Roles[0].KernelArtifactRef != nil {
							cp := *updatedMD.Spec.Roles[0].KernelArtifactRef
							refCopy = &cp
						}
						mutations = append(mutations, mdMutation{
							ref:        refCopy,
							hasBinding: updatedMD.Annotations[workercore.ModelDeploymentForgerBindingAnnotationKey] != "",
						})
					}
					return c.Update(ctx, obj, opts...)
				},
			})

			require.NoError(t, cli.Delete(context.Background(), mdf))

			r := &ModelDeploymentForgerReconciler{
				Client:    cli,
				APIReader: cli,
				Recorder:  ctrlrecord.NewFakeRecorder(16),
				Now:       func() time.Time { return now },
			}
			req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}
			_, err = r.Reconcile(context.Background(), req)
			require.NoError(t, err)

			assert.True(t, kerrors.IsNotFound(cli.Get(context.Background(), req.NamespacedName, &workercore.ModelDeploymentForger{})))

			var liveMD workercore.ModelDeployment
			require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(md), &liveMD))
			assert.Equal(t, tc.wantRef, liveMD.Spec.Roles[0].KernelArtifactRef)
			assert.Empty(t, liveMD.Annotations[workercore.ModelDeploymentForgerBindingAnnotationKey])
			assert.Empty(t, liveMD.Annotations[workercore.ModelDeploymentForgerDecisionAnnotationKey])

			require.Len(t, mutations, 2, "rollback must update KernelArtifactRef while holding binding before releasing binding")
			assert.Equal(t, tc.wantRef, mutations[0].ref)
			assert.True(t, mutations[0].hasBinding)
			assert.Equal(t, tc.wantRef, mutations[1].ref)
			assert.False(t, mutations[1].hasBinding)
		})
	}
}

func TestModelDeploymentForger_RemovedRoleRollsBackCanaryAndCleansSandbox(t *testing.T) {
	now := time.Date(2026, 11, 27, 23, 59, 30, 0, time.UTC)

	cases := []struct {
		name           string
		canaryArtifact string
		prevArtifact   string
		prevGens       []workercore.ModelDeploymentForgerGenerationStatus
		failFirstWrite bool
		wantPrefillRef *core.LocalObjectReference
	}{
		{
			name:           "reverts removed prefill canary gen-2 to gen-1 and cleans up prefill sandbox while preserving decode",
			canaryArtifact: "qwen-decode-forger-prefill-gen-2",
			prevArtifact:   "qwen-decode-forger-prefill-gen-1",
			prevGens: []workercore.ModelDeploymentForgerGenerationStatus{{
				Generation:   1,
				ArtifactName: "qwen-decode-forger-prefill-gen-1",
				Outcome:      workercore.ModelDeploymentForgerGenerationOutcomePromoted,
			}},
			wantPrefillRef: &core.LocalObjectReference{Name: "qwen-decode-forger-prefill-gen-1"},
		},
		{
			name:           "reverts removed prefill canary gen-1 to nil stock kernels",
			canaryArtifact: "qwen-decode-forger-prefill-gen-1",
			prevArtifact:   "",
			wantPrefillRef: nil,
		},
		{
			name:           "retains removed role in status when rollback fails transiently and completes on retry",
			canaryArtifact: "qwen-decode-forger-prefill-gen-2",
			prevArtifact:   "qwen-decode-forger-prefill-gen-1",
			failFirstWrite: true,
			wantPrefillRef: &core.LocalObjectReference{Name: "qwen-decode-forger-prefill-gen-1"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const decodeCommitted = "qwen-decode-forger-decode-gen-1"
			bindRaw, err := json.Marshal(workercore.ModelDeploymentForgerBinding{
				ForgerName: "qwen-decode-forger",
				ForgerUID:  "mdf-uid-1",
				Term:       2,
			})
			require.NoError(t, err)
			decRaw, err := json.Marshal(forgerDecisionPayload{
				ModelDeploymentForgerDecision: workercore.ModelDeploymentForgerDecision{
					DecisionID: formatForgerDecisionID("mdf-uid-1", 2, 1, now.Add(-30*time.Second)),
					Term:       2,
					KernelArtifacts: map[string]string{
						"prefill": tc.canaryArtifact,
						"decode":  decodeCommitted,
					},
				},
				RolePromotedAt: map[string]int64{
					"prefill": now.Add(-30 * time.Second).UnixNano(),
					"decode":  now.Add(-10 * time.Minute).UnixNano(),
				},
			})
			require.NoError(t, err)

			md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
				d.Spec.Router = &workercore.ModelDeploymentRouter{Name: workercore.ModelDeploymentRouterLLMD}
				d.Spec.Roles = []workercore.ModelDeploymentRole{
					{
						Name:              "prefill",
						Kind:              workercore.ModelDeploymentRoleKindPrefill,
						Replicas:          1,
						AcceleratorType:   "h20-8x",
						KernelArtifactRef: &core.LocalObjectReference{Name: tc.canaryArtifact},
					},
					{
						Name:              "decode",
						Kind:              workercore.ModelDeploymentRoleKindDecode,
						Replicas:          1,
						AcceleratorType:   "h20-8x",
						KernelArtifactRef: &core.LocalObjectReference{Name: decodeCommitted},
					},
				}
				d.Annotations = map[string]string{
					workercore.ModelDeploymentForgerBindingAnnotationKey:  string(bindRaw),
					workercore.ModelDeploymentForgerDecisionAnnotationKey: string(decRaw),
				}
			})

			prefillSBName, prefillCMName := forgerSandboxObjectNames("qwen-decode-forger", "prefill", 2, "a1b2c3d4")
			prefillOrphanName, _ := forgerSandboxObjectNames("qwen-decode-forger", "prefill", 1, "deadbeef")
			decodeSBName, decodeCMName := forgerSandboxObjectNames("qwen-decode-forger", "decode", 2, "e5f60718")

			mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
				f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
				f.Generation = 2
				f.Spec.Mode = workercore.ModelDeploymentForgerModeActive
				f.Spec.Roles = []workercore.ModelDeploymentForgerRoleSpec{{
					Name:                    "decode",
					MaxKernelsPerGeneration: 4,
					MinSpeedupRatio:         "1.05",
				}}
				f.Status.ObservedGeneration = 1
				f.Status.Binding = &workercore.ModelDeploymentForgerBindingStatus{
					TargetUID:  string(md.UID),
					TargetName: md.Name,
					Term:       2,
				}
				fin := meta.NewTime(now.Add(-5 * time.Minute))
				f.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{
					{
						Name:                   "prefill",
						Phase:                  workercore.ModelDeploymentForgerRolePhasePromoting,
						ActiveGeneration:       2,
						ActiveKernelArtifact:   tc.canaryArtifact,
						PreviousKernelArtifact: tc.prevArtifact,
						Generations:            tc.prevGens,
						ActiveSandbox: &workercore.ModelDeploymentForgerSandboxStatus{
							PodName:       prefillSBName,
							ConfigMapName: prefillCMName,
						},
					},
					{
						Name:                 "decode",
						Phase:                workercore.ModelDeploymentForgerRolePhaseForging,
						ActiveGeneration:     2,
						ActiveKernelArtifact: decodeCommitted,
						ActiveSandbox: &workercore.ModelDeploymentForgerSandboxStatus{
							PodName:       decodeSBName,
							PodUID:        "uid-decode-sb",
							ConfigMapName: decodeCMName,
							StartedAt:     ptr.To(meta.NewTime(now.Add(-10 * time.Second))),
						},
						Generations: []workercore.ModelDeploymentForgerGenerationStatus{{
							Generation:   1,
							ArtifactName: decodeCommitted,
							Outcome:      workercore.ModelDeploymentForgerGenerationOutcomePromoted,
							FinishedAt:   &fin,
						}},
					},
				}
			})

			ownerRef := meta.OwnerReference{
				APIVersion: workercore.SchemeGroupVersion.String(),
				Kind:       "ModelDeploymentForger",
				Name:       mdf.Name,
				UID:        mdf.UID,
				Controller: ptr.To(true),
			}
			prefillSBPod := &core.Pod{
				ObjectMeta: meta.ObjectMeta{
					Namespace:       mdf.Namespace,
					Name:            prefillSBName,
					UID:             "uid-prefill-sb",
					OwnerReferences: []meta.OwnerReference{ownerRef},
					Labels: map[string]string{
						modelforger.SandboxLabelName:     "model-deployment-forger",
						modelforger.SandboxLabelInstance: mdf.Name,
						modelforger.SandboxLabelRole:     "prefill",
					},
				},
			}
			prefillOrphanPod := &core.Pod{
				ObjectMeta: meta.ObjectMeta{
					Namespace:       mdf.Namespace,
					Name:            prefillOrphanName,
					UID:             "uid-prefill-orphan",
					OwnerReferences: []meta.OwnerReference{ownerRef},
					Labels: map[string]string{
						modelforger.SandboxLabelName:     "model-deployment-forger",
						modelforger.SandboxLabelInstance: mdf.Name,
						modelforger.SandboxLabelRole:     "prefill",
					},
				},
			}
			prefillSBCM := &core.ConfigMap{
				ObjectMeta: meta.ObjectMeta{
					Namespace:       mdf.Namespace,
					Name:            prefillCMName,
					OwnerReferences: []meta.OwnerReference{ownerRef},
					Labels: map[string]string{
						modelforger.SandboxLabelName:     "model-deployment-forger",
						modelforger.SandboxLabelInstance: mdf.Name,
						modelforger.SandboxLabelRole:     "prefill",
					},
				},
			}
			decodeSBPod := &core.Pod{
				ObjectMeta: meta.ObjectMeta{
					Namespace:       mdf.Namespace,
					Name:            decodeSBName,
					UID:             "uid-decode-sb",
					OwnerReferences: []meta.OwnerReference{ownerRef},
					Labels: map[string]string{
						modelforger.SandboxLabelName:     "model-deployment-forger",
						modelforger.SandboxLabelInstance: mdf.Name,
						modelforger.SandboxLabelRole:     "decode",
					},
				},
			}
			decodeSBCM := &core.ConfigMap{
				ObjectMeta: meta.ObjectMeta{
					Namespace:       mdf.Namespace,
					Name:            decodeCMName,
					OwnerReferences: []meta.OwnerReference{ownerRef},
					Labels: map[string]string{
						modelforger.SandboxLabelName:     "model-deployment-forger",
						modelforger.SandboxLabelInstance: mdf.Name,
						modelforger.SandboxLabelRole:     "decode",
					},
				},
			}

			var failedOnce atomic.Bool
			baseCli := newForgerTestFakeClient(md, mdf, prefillSBPod, prefillOrphanPod, prefillSBCM, decodeSBPod, decodeSBCM)
			cli := interceptor.NewClient(baseCli.(ctrlcli.WithWatch), interceptor.Funcs{
				Update: func(ctx context.Context, c ctrlcli.WithWatch, obj ctrlcli.Object, opts ...ctrlcli.UpdateOption) error {
					if _, isMD := obj.(*workercore.ModelDeployment); isMD && tc.failFirstWrite && failedOnce.CompareAndSwap(false, true) {
						return errors.New("transient apiserver conflict")
					}
					return c.Update(ctx, obj, opts...)
				},
			})

			r := &ModelDeploymentForgerReconciler{
				Client:    cli,
				APIReader: cli,
				Recorder:  ctrlrecord.NewFakeRecorder(16),
				Now:       func() time.Time { return now },
			}
			r.rememberProbe(mdf.UID, "prefill", forgerProbeAttempt{PodName: "prefill-0", StartedAt: now})
			r.rememberPromotion(mdf.UID, "prefill", forgerPromotionAttempt{ArtifactName: tc.canaryArtifact, StartedAt: now})

			req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}
			if tc.failFirstWrite {
				_, err = r.Reconcile(context.Background(), req)
				require.Error(t, err)

				var midMDF workercore.ModelDeploymentForger
				require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &midMDF))
				require.NotNil(t, findForgerRoleStatus(&midMDF, "prefill"),
					"removed role must stay in status.roles until rollback succeeds")
			}

			_, err = r.Reconcile(context.Background(), req)
			require.NoError(t, err)

			_, hasProbe := r.loadProbe(mdf.UID, "prefill")
			assert.False(t, hasProbe)
			_, hasPromo := r.loadPromotion(mdf.UID, "prefill")
			assert.False(t, hasPromo)

			assert.True(t, kerrors.IsNotFound(cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(prefillSBPod), &core.Pod{})))
			assert.True(t, kerrors.IsNotFound(cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(prefillOrphanPod), &core.Pod{})))
			assert.True(t, kerrors.IsNotFound(cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(prefillSBCM), &core.ConfigMap{})))
			require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(decodeSBPod), &core.Pod{}))
			require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(decodeSBCM), &core.ConfigMap{}))

			var liveMD workercore.ModelDeployment
			require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(md), &liveMD))
			assert.Equal(t, tc.wantPrefillRef, liveMD.Spec.Roles[0].KernelArtifactRef)
			assert.Equal(t, &core.LocalObjectReference{Name: decodeCommitted}, liveMD.Spec.Roles[1].KernelArtifactRef)

			decAfter, hasDecAfter, decErr := readForgerDecision(&liveMD)
			require.NoError(t, decErr)
			require.True(t, hasDecAfter)
			_, prefillInDec := decAfter.KernelArtifacts["prefill"]
			assert.False(t, prefillInDec)
			_, prefillInPromotedAt := decAfter.RolePromotedAt["prefill"]
			assert.False(t, prefillInPromotedAt)
			assert.Equal(t, decodeCommitted, decAfter.KernelArtifacts["decode"])

			var liveMDF workercore.ModelDeploymentForger
			require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &liveMDF))
			assert.Nil(t, findForgerRoleStatus(&liveMDF, "prefill"))
			decodeRS := findForgerRoleStatus(&liveMDF, "decode")
			require.NotNil(t, decodeRS)
			assert.Equal(t, decodeCommitted, decodeRS.ActiveKernelArtifact)
		})
	}
}

func TestModelDeploymentForger_LaunchForgeSandboxPodSpecRendering(t *testing.T) {
	now := time.Date(2026, 11, 27, 18, 0, 0, 0, time.UTC)
	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	ms := newMockSentinelServer(t, key1)
	payload := ms.ProbePayload

	findInitContainer := func(t *testing.T, pod *core.Pod, name string) core.Container {
		t.Helper()
		for i := range pod.Spec.InitContainers {
			if pod.Spec.InitContainers[i].Name == name {
				return pod.Spec.InitContainers[i]
			}
		}
		t.Fatalf("initContainer %q not found in pod %s", name, pod.Name)
		return core.Container{}
	}

	cases := []struct {
		name                 string
		mutateAT             func(*worker.AcceleratorType)
		rolePullSecrets      []core.LocalObjectReference
		sandboxPullSecrets   []core.LocalObjectReference
		resources            *workercore.ModelDeploymentForgerSandboxResources
		wantPullSecrets      []core.LocalObjectReference
		wantResourceRequests map[core.ResourceName]resource.Quantity
		absentResources      []core.ResourceName
	}{
		{
			name:            "exclusive default renders whole GPU with runner args env envFrom and role imagePullSecrets fallback",
			rolePullSecrets: []core.LocalObjectReference{{Name: "role-pull-secret"}},
			resources: &workercore.ModelDeploymentForgerSandboxResources{
				CPU:          ptr.To(resource.MustParse("8")),
				RAM:          ptr.To(resource.MustParse("32Gi")),
				LocalStorage: ptr.To(resource.MustParse("20Gi")),
			},
			wantPullSecrets: []core.LocalObjectReference{{Name: "role-pull-secret"}},
			wantResourceRequests: map[core.ResourceName]resource.Quantity{
				"nvidia.com/gpu":              resource.MustParse("1"),
				core.ResourceCPU:              resource.MustParse("8"),
				core.ResourceMemory:           resource.MustParse("32Gi"),
				core.ResourceEphemeralStorage: resource.MustParse("20Gi"),
			},
			absentResources: []core.ResourceName{
				"nvidia.com/gpu.sliced",
				"nvidia.com/gpu.partitioned",
			},
		},
		{
			name: "sliced acceleratorSlicedMemoryPercentage 50 renders sliced GPU resources and merges sandbox imagePullSecrets",
			mutateAT: func(at *worker.AcceleratorType) {
				at.Status.Detail.SlicedDetail.Logical.Count = 128
			},
			rolePullSecrets:    []core.LocalObjectReference{{Name: "role-pull-secret"}},
			sandboxPullSecrets: []core.LocalObjectReference{{Name: "sandbox-pull-secret"}, {Name: "role-pull-secret"}},
			resources: &workercore.ModelDeploymentForgerSandboxResources{
				AcceleratorSlicedMemoryPercentage: 50,
			},
			wantPullSecrets: []core.LocalObjectReference{
				{Name: "role-pull-secret"},
				{Name: "sandbox-pull-secret"},
			},
			wantResourceRequests: map[core.ResourceName]resource.Quantity{
				"nvidia.com/gpu.sliced":                   resource.MustParse("1"),
				"nvidia.com/gpu.sliced.memory-percentage": resource.MustParse("50"),
			},
			absentResources: []core.ResourceName{
				"nvidia.com/gpu",
				"nvidia.com/gpu.partitioned",
			},
		},
		{
			name: "partitioned acceleratorPartitionedProfile 3g.40gb renders MIG partitioned GPU resources",
			mutateAT: func(at *worker.AcceleratorType) {
				at.Status.Detail.Memory = "80Gi"
				at.Status.Detail.SlicedDetail.Physical = workercore.AcceleratorSlicedPhysicalDetail{
					Count: 2,
					Profiles: []workercore.AcceleratorSlicedPhysicalDetailProfile{
						{Name: "3g.40gb", MemoryMib: 40 << 10, Count: 2},
					},
				}
			},
			sandboxPullSecrets: []core.LocalObjectReference{{Name: "mig-pull-secret"}},
			resources: &workercore.ModelDeploymentForgerSandboxResources{
				AcceleratorPartitionedProfile: "3g.40gb",
			},
			wantPullSecrets: []core.LocalObjectReference{{Name: "mig-pull-secret"}},
			wantResourceRequests: map[core.ResourceName]resource.Quantity{
				"nvidia.com/gpu.partitioned":             resource.MustParse("1"),
				"nvidia.com/gpu.partitioned.mig-3g.40gb": resource.MustParse("1"),
			},
			absentResources: []core.ResourceName{
				"nvidia.com/gpu",
				"nvidia.com/gpu.sliced",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v1AT := newRenderAcceleratorType(func(at *worker.AcceleratorType) {
				at.Name = "h20-sandbox-at"
				at.Status.Entrance = "queue-for-h20-sandbox"
				at.Status.Detail.Manufacturer = nodefeature.ManufacturerNVIDIA
				at.Status.Detail.Memory = "80Gi"
				if tc.mutateAT != nil {
					tc.mutateAT(at)
				}
			})
			v1alpha1AT := (*workercore.AcceleratorType)(v1AT.DeepCopy())
			v1alpha1AT.TypeMeta = meta.TypeMeta{}

			node0 := newForgerTestNode("node-0")
			md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
				d.Spec.Roles[0].Replicas = 1
				d.Spec.Roles[0].AcceleratorType = v1AT.Name
				d.Spec.Roles[0].ImagePullSecrets = slices.Clone(tc.rolePullSecrets)
			})
			mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
				f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
				f.Spec.Mode = workercore.ModelDeploymentForgerModeShadow
				f.Spec.Probe.MinActiveRequests = ptr.To[int32](0)
				f.Spec.Sandbox = workercore.ModelDeploymentForgerSandboxSpec{
					RunnerMode:            workercore.ModelDeploymentForgerRunnerModeExternal,
					ActiveDeadlineSeconds: 900,
					ImagePullSecrets:      slices.Clone(tc.sandboxPullSecrets),
					Resources:             tc.resources,
					Runner: &workercore.ModelDeploymentForgerSandboxRunner{
						Image:   "registry.local/forge-runner:v1",
						Command: []string{"/usr/local/bin/forge-runner"},
						Args:    []string{"--beam-width", "4", "--fast"},
						Env: []workercore.ModelDeploymentForgerSandboxEnvVar{
							{Name: "FORGE_OPT_LEVEL", Value: "3"},
							{
								Name: "FORGE_API_KEY",
								ValueFrom: &workercore.ModelDeploymentForgerSandboxEnvVarSource{
									SecretKeyRef: &core.SecretKeySelector{
										LocalObjectReference: core.LocalObjectReference{Name: "runner-secret"},
										Key:                  "api-key",
									},
								},
							},
						},
						EnvFrom: []core.EnvFromSource{
							{
								Prefix: "CFG_",
								ConfigMapRef: &core.ConfigMapEnvSource{
									LocalObjectReference: core.LocalObjectReference{Name: "runner-config"},
								},
							},
						},
					},
				}
			})
			leaderPod := &core.Pod{
				ObjectMeta: meta.ObjectMeta{
					Namespace: md.Namespace,
					Name:      "qwen-pd-decode-0",
					UID:       "leader-render-uid",
					Labels: map[string]string{
						modelDeploymentLabelKeyName:        modelDeploymentLabelValueName,
						modelDeploymentLabelKeyInstance:    md.Name,
						modelDeploymentLabelKeyComponent:   "decode",
						modelDeploymentReplicaOrdinalLabel: "0",
					},
				},
				Spec: core.PodSpec{NodeName: "node-0", Containers: []core.Container{{Name: modelDeploymentMainContainerName}}},
			}

			cli := newForgerTestFakeClient(v1AT, v1alpha1AT, node0, md, mdf, leaderPod)
			markServingPodReadyEligible(t, cli, leaderPod, "node-0", "10.0.0.10", 8000)

			r := &ModelDeploymentForgerReconciler{
				Client:        cli,
				APIReader:     cli,
				Recorder:      ctrlrecord.NewFakeRecorder(32),
				Now:           func() time.Time { return now },
				OperatorImage: "gpustack/gpustack-operator:test",
				ProbeClient: &stubProbeClient{
					readyResp: &runtimecontrol.ReadyResponse{Ready: true, BootID: "b1"},
					startResp: &runtimecontrol.ProbeResponse{State: runtimecontrol.ProbeStateCompleted, BootID: "b1", Payload: payload},
				},
			}

			req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}
			_, err := r.Reconcile(context.Background(), req)
			require.NoError(t, err)

			var gotMDF workercore.ModelDeploymentForger
			require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &gotMDF))
			rs := findForgerRoleStatus(&gotMDF, "decode")
			require.NotNil(t, rs)
			assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseForging, rs.Phase)
			require.NotNil(t, rs.ActiveSandbox)

			var sbPod core.Pod
			require.NoError(t, cli.Get(context.Background(), types.NamespacedName{
				Namespace: mdf.Namespace,
				Name:      rs.ActiveSandbox.PodName,
			}, &sbPod))

			require.NotNil(t, sbPod.Spec.ActiveDeadlineSeconds)
			assert.Equal(t, int64(900), *sbPod.Spec.ActiveDeadlineSeconds)
			assert.Equal(t, tc.wantPullSecrets, sbPod.Spec.ImagePullSecrets)

			runnerCtr := findInitContainer(t, &sbPod, modelforger.RunnerContainerName)
			verifierCtr := findInitContainer(t, &sbPod, modelforger.VerifierContainerName)

			assert.Equal(t, "registry.local/forge-runner:v1", runnerCtr.Image)
			assert.Equal(t, []string{"/usr/local/bin/forge-runner"}, runnerCtr.Command)
			assert.Equal(t, []string{"--beam-width", "4", "--fast"}, runnerCtr.Args)
			require.Len(t, runnerCtr.EnvFrom, 1)
			assert.Equal(t, "CFG_", runnerCtr.EnvFrom[0].Prefix)
			require.NotNil(t, runnerCtr.EnvFrom[0].ConfigMapRef)
			assert.Equal(t, "runner-config", runnerCtr.EnvFrom[0].ConfigMapRef.Name)

			envByName := make(map[string]core.EnvVar, len(runnerCtr.Env))
			for _, ev := range runnerCtr.Env {
				envByName[ev.Name] = ev
			}
			assert.Equal(t, "3", envByName["FORGE_OPT_LEVEL"].Value)
			require.NotNil(t, envByName["FORGE_API_KEY"].ValueFrom)
			require.NotNil(t, envByName["FORGE_API_KEY"].ValueFrom.SecretKeyRef)
			assert.Equal(t, "runner-secret", envByName["FORGE_API_KEY"].ValueFrom.SecretKeyRef.Name)
			assert.Equal(t, "api-key", envByName["FORGE_API_KEY"].ValueFrom.SecretKeyRef.Key)
			assert.Equal(t, modelforger.InputMountPath, envByName["GPUSTACK_FORGE_INPUT_DIR"].Value)
			assert.Equal(t, modelforger.OutputMountPath, envByName["GPUSTACK_FORGE_OUTPUT_DIR"].Value)

			for _, ctr := range []core.Container{runnerCtr, verifierCtr} {
				for resName, wantQty := range tc.wantResourceRequests {
					gotReq, hasReq := ctr.Resources.Requests[resName]
					require.True(t, hasReq, "container %s missing request %s", ctr.Name, resName)
					assert.True(t, wantQty.Equal(gotReq), "container %s request %s: want %s, got %s", ctr.Name, resName, wantQty.String(), gotReq.String())

					gotLim, hasLim := ctr.Resources.Limits[resName]
					require.True(t, hasLim, "container %s missing limit %s", ctr.Name, resName)
					assert.True(t, wantQty.Equal(gotLim), "container %s limit %s: want %s, got %s", ctr.Name, resName, wantQty.String(), gotLim.String())
				}
				for _, absent := range tc.absentResources {
					_, hasReq := ctr.Resources.Requests[absent]
					assert.False(t, hasReq, "container %s unexpectedly requested %s", ctr.Name, absent)
					_, hasLim := ctr.Resources.Limits[absent]
					assert.False(t, hasLim, "container %s unexpectedly limited %s", ctr.Name, absent)
				}
			}
		})
	}
}

func TestModelDeploymentForger_RunnerBudgetKeyTrimming(t *testing.T) {
	maxPerGeneration := int32(forgerDefaultMaxKernels)
	cases := []struct {
		name              string
		deadlineSeconds   int32
		keyCount          int
		wantKeptCount     int
		wantPerKeySeconds int32
	}{
		{"deadline 60 keys 0 keeps none", 60, 0, 0, 0},
		{"deadline 60 keys 1 floor holds one key", 60, 1, 1, 36},
		{"deadline 60 keys 16 trims to the floor", 60, 16, 1, 36},
		{"deadline 299 keys 0 keeps none", 299, 0, 0, 0},
		{"deadline 299 keys 1 keeps one key", 299, 1, 1, 180},
		{"deadline 299 keys 16 trims to 3", 299, 16, 3, 60},
		{"deadline 300 keys 0 keeps none", 300, 0, 0, 0},
		{"deadline 300 keys 1 keeps one key", 300, 1, 1, 180},
		{"deadline 300 keys 16 trims to 3", 300, 16, 3, 60},
		{"deadline 1800 keys 0 keeps none", 1800, 0, 0, 0},
		{"deadline 1800 keys 1 keeps one key", 1800, 1, 1, 1080},
		{"deadline 1800 keys 16 caps at maxKernelsPerGeneration", 1800, 16, 4, 270},
		{"deadline 4500 keys 16 caps at maxKernelsPerGeneration", 4500, 16, 4, 675},
		{"deadline 14400 keys 0 keeps none", 14400, 0, 0, 0},
		{"deadline 14400 keys 1 keeps one key", 14400, 1, 1, 12600},
		{"deadline 14400 keys 16 caps at maxKernelsPerGeneration", 14400, 16, 4, 3150},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			keys := make([]string, tc.keyCount)
			for i := range keys {
				keys[i] = fmt.Sprintf("vllm/0.19/nvidia/sm_90a/rmsnorm/budget-key-%02d", i)
			}
			budget := forgeRunnerBudget(tc.deadlineSeconds)
			maxKeys := max(int32(1), budget/60)
			kept, perKeySeconds := effectiveForgeKeys(keys, maxPerGeneration, tc.deadlineSeconds)

			assert.Equal(t, int32(modelforger.DeriveRunnerWallTimeBudgetSeconds(int64(tc.deadlineSeconds))), budget)
			assert.Len(t, kept, tc.wantKeptCount)
			assert.Equal(t, tc.wantPerKeySeconds, perKeySeconds)
			if tc.wantKeptCount == 0 {
				assert.Empty(t, kept)
				assert.Equal(t, int32(0), perKeySeconds, "per-key timeout must be 0 when no keys fit")
			} else {
				assert.Equal(t, keys[:tc.wantKeptCount], kept, "kept keys must be the first keys in probe order")
				assert.Equal(t, budget/int32(tc.wantKeptCount), perKeySeconds)
			}

			n := int32(len(kept))
			assert.LessOrEqual(t, n*perKeySeconds, budget, "n * perKey must stay within the runner budget")
			assert.LessOrEqual(t, n, maxKeys)
			assert.LessOrEqual(t, n, int32(len(keys)))
			assert.LessOrEqual(t, n, maxPerGeneration)
		})
	}
}

func TestModelDeploymentForger_ForgingPhaseTrimsKeysToRunnerBudget(t *testing.T) {
	now := time.Date(2026, 11, 27, 19, 30, 0, 0, time.UTC)

	// 16 distinct eligible bottlenecks in descending GPU-time-share order.
	var keys []string
	var definitions []runtimecontrol.ProbeDefinition
	var bottlenecks []runtimecontrol.ProbeBottleneck
	for i := 0; i < 16; i++ {
		hidden := int64(4096 + i*64)
		key := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, hidden)
		keys = append(keys, key)
		definitions = append(definitions, runtimecontrol.ProbeDefinition{
			Name:           fmt.Sprintf("rmsnorm_h%d", hidden),
			OpType:         modelkernelkey.OpFamilyRMSNorm,
			LocalKernelKey: key,
			Axes: map[string]runtimecontrol.ProbeAxisSpec{
				"num_tokens":  {Type: "var"},
				"hidden_size": {Type: "const", Value: ptr.To(hidden)},
			},
			Inputs: map[string]runtimecontrol.ProbeTensorSpec{
				"x":      {Shape: []string{"num_tokens", "hidden_size"}, Dtype: "bfloat16"},
				"weight": {Shape: []string{"hidden_size"}, Dtype: "bfloat16"},
			},
			Outputs: map[string]runtimecontrol.ProbeTensorSpec{
				"out": {Shape: []string{"num_tokens", "hidden_size"}, Dtype: "bfloat16"},
			},
			Reference: "def run(x, weight): return x * weight",
		})
		bottlenecks = append(bottlenecks, runtimecontrol.ProbeBottleneck{
			LocalKernelKey:      key,
			OpFamily:            modelkernelkey.OpFamilyRMSNorm,
			GPUTimeUs:           1000.0 - float64(i)*10,
			GPUTimeSharePercent: 30.0 - float64(i),
			CallCount:           8,
		})
	}
	payload := &runtimecontrol.ProbePayload{
		SchemaVersion: modelforger.FlashInferTraceSchemaVersion,
		Engine:        "vLLM",
		EngineVersion: "0.19.0",
		Manufacturer:  nodefeature.ManufacturerNVIDIA,
		Architecture:  "sm_90a",
		Definitions:   definitions,
		Bottlenecks:   bottlenecks,
	}

	// deadline 360 halves to a 180-second runner budget; max(1, 180/60) holds 3 keys, far below the
	// per-generation cap of 16, so the budget alone trims 16 keys to 3 at 60 seconds each.
	node0 := newForgerTestNode("node-0")
	md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		d.Spec.Roles[0].Replicas = 1
	})
	mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
		f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
		f.Spec.Probe.MinActiveRequests = ptr.To[int32](0)
		f.Spec.Roles[0].MaxKernelsPerGeneration = 16
		f.Spec.Sandbox.ActiveDeadlineSeconds = 360
	})
	leaderPod := &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Namespace: md.Namespace,
			Name:      "qwen-pd-decode-0",
			UID:       "leader-budget-uid",
			Labels: map[string]string{
				modelDeploymentLabelKeyName:        modelDeploymentLabelValueName,
				modelDeploymentLabelKeyInstance:    md.Name,
				modelDeploymentLabelKeyComponent:   "decode",
				modelDeploymentReplicaOrdinalLabel: "0",
			},
		},
		Spec: core.PodSpec{NodeName: "node-0", Containers: []core.Container{{Name: modelDeploymentMainContainerName}}},
	}

	cli := newForgerTestFakeClient(node0, md, mdf, leaderPod)
	markServingPodReadyEligible(t, cli, leaderPod, "node-0", "10.0.0.10", 8000)

	rec := ctrlrecord.NewFakeRecorder(32)
	r := &ModelDeploymentForgerReconciler{
		Client:        cli,
		APIReader:     cli,
		Recorder:      rec,
		Now:           func() time.Time { return now },
		OperatorImage: "gpustack/gpustack-operator:test",
		ProbeClient: &stubProbeClient{
			readyResp: &runtimecontrol.ReadyResponse{Ready: true, BootID: "b1"},
			startResp: &runtimecontrol.ProbeResponse{State: runtimecontrol.ProbeStateCompleted, BootID: "b1", Payload: payload},
		},
	}
	req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}
	_, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)

	var got workercore.ModelDeploymentForger
	require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
	rs := findForgerRoleStatus(&got, "decode")
	require.NotNil(t, rs)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseForging, rs.Phase)
	require.NotNil(t, rs.ActiveSandbox)
	assert.Equal(t, int64(1), rs.ActiveGeneration)

	var sbPod core.Pod
	require.NoError(t, cli.Get(context.Background(), types.NamespacedName{
		Namespace: mdf.Namespace,
		Name:      rs.ActiveSandbox.PodName,
	}, &sbPod))
	require.NotNil(t, sbPod.Spec.ActiveDeadlineSeconds)
	assert.Equal(t, int64(360), *sbPod.Spec.ActiveDeadlineSeconds)

	var cm core.ConfigMap
	require.NoError(t, cli.Get(context.Background(), types.NamespacedName{
		Namespace: mdf.Namespace,
		Name:      rs.ActiveSandbox.ConfigMapName,
	}, &cm))
	var freq modelforger.ForgeRequest
	require.NoError(t, json.Unmarshal([]byte(cm.Data[modelforger.ForgeRequestFileName]), &freq))
	assert.Equal(t, keys[:3], freq.TargetKernelKeys, "the request must carry only the keys the runner budget holds")
	assert.Equal(t, int32(72), freq.PerKernelTimeoutSeconds)
	assert.Equal(t, int64(216), freq.WallTimeBudgetSeconds)
	assert.Len(t, freq.BaselineLatenciesUs, 3, "baseline latencies must follow the trimmed keys")
	for _, key := range freq.TargetKernelKeys {
		assert.Contains(t, freq.BaselineLatenciesUs, key)
	}

	// Definitions ride along only for the trimmed keys; every non-request entry maps back to a target key.
	keptSet := make(map[string]struct{}, len(freq.TargetKernelKeys))
	for _, key := range freq.TargetKernelKeys {
		keptSet[key] = struct{}{}
	}
	for dataKey, raw := range cm.Data {
		if dataKey == modelforger.ForgeRequestFileName {
			continue
		}
		var def modelforger.Definition
		require.NoError(t, json.Unmarshal([]byte(raw), &def), "non-request entry %q must be a definition", dataKey)
		assert.Contains(t, keptSet, def.LocalKernelKey, "definition %q must belong to a kept key", dataKey)
	}

	// The trimmed count is logged on the generation.
	var trimEvent string
	collecting := true
	for collecting {
		select {
		case ev := <-rec.Events:
			if strings.Contains(ev, "ForgeKeysTrimmed") {
				trimEvent = ev
			}
		default:
			collecting = false
		}
	}
	require.NotEmpty(t, trimEvent, "expected a ForgeKeysTrimmed event on the generation")
	assert.Contains(t, trimEvent, "trimmed 13 forge keys")
	assert.Contains(t, trimEvent, "role decode generation 1")
	assert.Contains(t, trimEvent, "72 seconds each")
}

func TestModelDeploymentForger_RunnerFingerprintQuarantineReforge(t *testing.T) {
	t.Run("forgerRunnerFingerprint is nil-safe and sensitive to image command args env and envFrom", func(t *testing.T) {
		assert.Len(t, forgerRunnerFingerprint(nil), 16)

		base := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
			f.Spec.Sandbox.RunnerMode = workercore.ModelDeploymentForgerRunnerModeExternal
			f.Spec.Sandbox.Runner = &workercore.ModelDeploymentForgerSandboxRunner{
				Image:   "registry.local/forge-runner:v1",
				Command: []string{"/bin/runner"},
				Args:    []string{"--beam", "2"},
				Env:     []workercore.ModelDeploymentForgerSandboxEnvVar{{Name: "OPT", Value: "1"}},
				EnvFrom: []core.EnvFromSource{{
					ConfigMapRef: &core.ConfigMapEnvSource{LocalObjectReference: core.LocalObjectReference{Name: "cm-a"}},
				}},
			}
		})
		baseFP := forgerRunnerFingerprint(base)
		assert.Len(t, baseFP, 16)

		nilRunner := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
			f.Spec.Sandbox.RunnerMode = workercore.ModelDeploymentForgerRunnerModeExternal
			f.Spec.Sandbox.Runner = nil
		})
		assert.NotEqual(t, baseFP, forgerRunnerFingerprint(nilRunner))

		mutations := []struct {
			name   string
			mutate func(*workercore.ModelDeploymentForgerSandboxRunner)
		}{
			{
				name:   "image changed",
				mutate: func(r *workercore.ModelDeploymentForgerSandboxRunner) { r.Image = "registry.local/forge-runner:v2" },
			},
			{
				name:   "command changed",
				mutate: func(r *workercore.ModelDeploymentForgerSandboxRunner) { r.Command = []string{"/bin/runner-v2"} },
			},
			{
				name:   "args changed",
				mutate: func(r *workercore.ModelDeploymentForgerSandboxRunner) { r.Args = []string{"--beam", "8"} },
			},
			{
				name: "env changed",
				mutate: func(r *workercore.ModelDeploymentForgerSandboxRunner) {
					r.Env = []workercore.ModelDeploymentForgerSandboxEnvVar{{Name: "OPT_V2", Value: "1"}}
				},
			},
			{
				name: "envFrom changed",
				mutate: func(r *workercore.ModelDeploymentForgerSandboxRunner) {
					r.EnvFrom = []core.EnvFromSource{{
						ConfigMapRef: &core.ConfigMapEnvSource{LocalObjectReference: core.LocalObjectReference{Name: "cm-b"}},
					}}
				},
			},
		}
		for _, mc := range mutations {
			cp := base.DeepCopy()
			mc.mutate(cp.Spec.Sandbox.Runner)
			assert.NotEqual(t, baseFP, forgerRunnerFingerprint(cp), mc.name)
		}
	})

	t.Run("updating runner.image or runner.args re-forges previously quarantined keys cleanly", func(t *testing.T) {
		now := time.Date(2026, 11, 27, 19, 0, 0, 0, time.UTC)
		key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
		ms := newMockSentinelServer(t, key1)
		payload := ms.ProbePayload

		cases := []struct {
			name              string
			mutateRunner      func(*workercore.ModelDeploymentForgerSandboxRunner)
			wantPhase         workercore.ModelDeploymentForgerRolePhase
			wantActiveSandbox bool
			wantOutcome       workercore.ModelDeploymentForgerGenerationOutcome
		}{
			{
				name:              "unchanged runner suppresses quarantined key",
				mutateRunner:      func(*workercore.ModelDeploymentForgerSandboxRunner) {},
				wantPhase:         workercore.ModelDeploymentForgerRolePhaseIdle,
				wantActiveSandbox: false,
				wantOutcome:       workercore.ModelDeploymentForgerGenerationOutcomeSkipped,
			},
			{
				name: "updated runner.image re-forges quarantined key",
				mutateRunner: func(r *workercore.ModelDeploymentForgerSandboxRunner) {
					r.Image = "registry.local/forge-runner:v2"
				},
				wantPhase:         workercore.ModelDeploymentForgerRolePhaseForging,
				wantActiveSandbox: true,
			},
			{
				name: "updated runner.args re-forges quarantined key",
				mutateRunner: func(r *workercore.ModelDeploymentForgerSandboxRunner) {
					r.Args = []string{"--search-budget", "64"}
				},
				wantPhase:         workercore.ModelDeploymentForgerRolePhaseForging,
				wantActiveSandbox: true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				node0 := newForgerTestNode("node-0")
				md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
					d.Spec.Roles[0].Replicas = 1
				})
				mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
					f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
					f.Spec.Mode = workercore.ModelDeploymentForgerModeShadow
					f.Spec.Probe.MinActiveRequests = ptr.To[int32](0)
					f.Spec.Sandbox.RunnerMode = workercore.ModelDeploymentForgerRunnerModeExternal
					f.Spec.Sandbox.Runner = &workercore.ModelDeploymentForgerSandboxRunner{
						Image: "registry.local/forge-runner:v1",
						Args:  []string{"--search-budget", "16"},
					}
				})
				initialFP := forgerRunnerFingerprint(mdf)

				quarantinedMKA := newNodeStoreKernelArtifact("qwen-decode-forger-decode-gen-1", md.Namespace, "1", "2", func(k *workercore.ModelKernelArtifact) {
					k.Labels = map[string]string{
						modelforger.SandboxLabelName:       "model-deployment-forger",
						modelforger.SandboxLabelInstance:   mdf.Name,
						modelforger.SandboxLabelRole:       "decode",
						modelforger.SandboxLabelGeneration: "1",
					}
					k.Annotations = map[string]string{
						forgerRunnerFingerprintAnnotationKey: initialFP,
						forgerTargetDeploymentAnnotationKey:  md.Name,
					}
					k.Spec.Compatibility.KernelKeys = []string{key1}
					k.Spec.Source.NodeStore.ForgerRef = workercore.ModelKernelArtifactForgerReference{
						Name: mdf.Name,
						UID:  string(mdf.UID),
					}
					k.Status.Quarantined = true
					k.Status.QuarantineReason = "UnsupportedKernelArtifact"
				})

				tc.mutateRunner(mdf.Spec.Sandbox.Runner)
				mdf.Generation++

				leaderPod := &core.Pod{
					ObjectMeta: meta.ObjectMeta{
						Namespace: md.Namespace,
						Name:      "qwen-pd-decode-0",
						UID:       "leader-q-uid",
						Labels: map[string]string{
							modelDeploymentLabelKeyName:        modelDeploymentLabelValueName,
							modelDeploymentLabelKeyInstance:    md.Name,
							modelDeploymentLabelKeyComponent:   "decode",
							modelDeploymentReplicaOrdinalLabel: "0",
						},
					},
					Spec: core.PodSpec{NodeName: "node-0", Containers: []core.Container{{Name: modelDeploymentMainContainerName}}},
				}

				cli := newForgerTestFakeClient(node0, md, mdf, quarantinedMKA, leaderPod)
				markServingPodReadyEligible(t, cli, leaderPod, "node-0", "10.0.0.10", 8000)

				r := &ModelDeploymentForgerReconciler{
					Client:        cli,
					APIReader:     cli,
					Recorder:      ctrlrecord.NewFakeRecorder(32),
					Now:           func() time.Time { return now },
					OperatorImage: "gpustack/gpustack-operator:test",
					ProbeClient: &stubProbeClient{
						readyResp: &runtimecontrol.ReadyResponse{Ready: true, BootID: "b1"},
						startResp: &runtimecontrol.ProbeResponse{State: runtimecontrol.ProbeStateCompleted, BootID: "b1", Payload: payload},
					},
				}

				req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}
				_, err := r.Reconcile(context.Background(), req)
				require.NoError(t, err)

				var gotMDF workercore.ModelDeploymentForger
				require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &gotMDF))
				rs := findForgerRoleStatus(&gotMDF, "decode")
				require.NotNil(t, rs)
				assert.Equal(t, tc.wantPhase, rs.Phase)
				if tc.wantActiveSandbox {
					require.NotNil(t, rs.ActiveSandbox)
					assert.Equal(t, int64(2), rs.ActiveGeneration)
				} else {
					assert.Nil(t, rs.ActiveSandbox)
					require.Len(t, rs.Generations, 1)
					assert.Equal(t, tc.wantOutcome, rs.Generations[0].Outcome)
				}
			})
		}
	})
}

func TestModelDeploymentForger_PatchUpgradeReusesArtifactWhileMinorUpgradeReforges(t *testing.T) {
	now := time.Date(2026, 11, 27, 23, 55, 0, 0, time.UTC)

	buildKey := func(ver string) string {
		k, err := modelkernelkey.Build(modelkernelkey.BuildSpec{
			Engine:        "vLLM",
			EngineVersion: ver,
			Manufacturer:  nodefeature.ManufacturerNVIDIA,
			Arch:          "sm_90a",
			OpFamily:      modelkernelkey.OpFamilyRMSNorm,
			ConstAxes:     map[string]int64{"hidden_size": 4096},
			InputDtypes:   []string{"bfloat16", "bfloat16"},
			OutputDtypes:  []string{"bfloat16"},
		})
		require.NoError(t, err)
		return k.String()
	}

	key085 := buildKey("0.8.5")
	key086 := buildKey("0.8.6")
	require.Equal(t, key085, key086)

	cases := []struct {
		name              string
		deploymentVersion string
		probeKey          string
		wantPhase         workercore.ModelDeploymentForgerRolePhase
		wantActiveSandbox bool
		wantOutcome       workercore.ModelDeploymentForgerGenerationOutcome
	}{
		{
			name:              "patch upgrade 0.8.5 to 0.8.6 reuses covered vllm/0.8 artifact",
			deploymentVersion: "0.8.6",
			probeKey:          key086,
			wantPhase:         workercore.ModelDeploymentForgerRolePhaseIdle,
			wantActiveSandbox: false,
			wantOutcome:       workercore.ModelDeploymentForgerGenerationOutcomeSkipped,
		},
		{
			name:              "minor upgrade 0.8.5 to 0.9.0 triggers new ForgeSandbox",
			deploymentVersion: "0.9.0",
			probeKey:          buildKey("0.9.0"),
			wantPhase:         workercore.ModelDeploymentForgerRolePhaseForging,
			wantActiveSandbox: true,
		},
		{
			name:              "pre-release 0.8.6rc1 does not match release vllm/0.8 artifact",
			deploymentVersion: "0.8.6rc1",
			probeKey:          buildKey("0.8.6rc1"),
			wantPhase:         workercore.ModelDeploymentForgerRolePhaseForging,
			wantActiveSandbox: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			node0 := newForgerTestNode("node-0")
			mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
				f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
				f.Spec.Mode = workercore.ModelDeploymentForgerModeActive
				f.Spec.Probe.MinActiveRequests = ptr.To[int32](0)
			})
			coveredMKA := newNodeStoreKernelArtifact("qwen-decode-forger-decode-gen-1", "team-a", "1", "2", func(k *workercore.ModelKernelArtifact) {
				k.Labels = map[string]string{
					modelforger.SandboxLabelName:       "model-deployment-forger",
					modelforger.SandboxLabelInstance:   mdf.Name,
					modelforger.SandboxLabelRole:       "decode",
					modelforger.SandboxLabelGeneration: "1",
				}
				k.Spec.Compatibility.EngineVersion = "0.8"
				k.Spec.Compatibility.KernelKeys = []string{key085}
				k.Spec.Source.NodeStore.ForgerRef = workercore.ModelKernelArtifactForgerReference{
					Name: mdf.Name,
					UID:  string(mdf.UID),
				}
			})
			md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
				d.Spec.Engine.Version = tc.deploymentVersion
				d.Spec.Engine.Image = "vllm/vllm-openai:v" + tc.deploymentVersion
				d.Spec.Roles[0].Image = "vllm/vllm-openai:v" + tc.deploymentVersion
				d.Spec.Roles[0].Replicas = 1
				d.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: coveredMKA.Name}
			})
			leaderPod := &core.Pod{
				ObjectMeta: meta.ObjectMeta{
					Namespace: md.Namespace,
					Name:      "qwen-pd-decode-0",
					UID:       "leader-patch-uid",
					Labels: map[string]string{
						modelDeploymentLabelKeyName:        modelDeploymentLabelValueName,
						modelDeploymentLabelKeyInstance:    md.Name,
						modelDeploymentLabelKeyComponent:   "decode",
						modelDeploymentReplicaOrdinalLabel: "0",
					},
				},
				Spec: core.PodSpec{NodeName: "node-0", Containers: []core.Container{{Name: modelDeploymentMainContainerName}}},
			}

			cli := newForgerTestFakeClient(node0, md, mdf, coveredMKA, leaderPod)
			markServingPodReadyEligible(t, cli, leaderPod, "node-0", "10.0.0.10", 8000)

			payload := &runtimecontrol.ProbePayload{
				SchemaVersion: modelforger.FlashInferTraceSchemaVersion,
				Engine:        "vLLM",
				EngineVersion: tc.deploymentVersion,
				Manufacturer:  nodefeature.ManufacturerNVIDIA,
				Architecture:  "sm_90a",
				Bottlenecks: []runtimecontrol.ProbeBottleneck{{
					LocalKernelKey:      tc.probeKey,
					OpFamily:            modelkernelkey.OpFamilyRMSNorm,
					GPUTimeUs:           180,
					GPUTimeSharePercent: 25,
					CallCount:           8,
				}},
			}
			r := &ModelDeploymentForgerReconciler{
				Client:        cli,
				APIReader:     cli,
				Recorder:      ctrlrecord.NewFakeRecorder(32),
				Now:           func() time.Time { return now },
				OperatorImage: "gpustack/gpustack-operator:test",
				ProbeClient: &stubProbeClient{
					readyResp: &runtimecontrol.ReadyResponse{Ready: true, BootID: "b1"},
					startResp: &runtimecontrol.ProbeResponse{State: runtimecontrol.ProbeStateCompleted, BootID: "b1", Payload: payload},
				},
			}

			req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}
			_, err := r.Reconcile(context.Background(), req)
			require.NoError(t, err)

			var gotMDF workercore.ModelDeploymentForger
			require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &gotMDF))
			rs := findForgerRoleStatus(&gotMDF, "decode")
			require.NotNil(t, rs)
			assert.Equal(t, tc.wantPhase, rs.Phase)
			if tc.wantActiveSandbox {
				require.NotNil(t, rs.ActiveSandbox)
				assert.Equal(t, int64(2), rs.ActiveGeneration)
			} else {
				assert.Nil(t, rs.ActiveSandbox)
				require.Len(t, rs.Generations, 1)
				assert.Equal(t, tc.wantOutcome, rs.Generations[0].Outcome)
			}
		})
	}
}

func TestModelDeploymentForgerReconcileUsesLiveAPIReaderForFreshSandbox(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	node0 := newForgerTestNode("node-0")
	md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		d.Spec.Roles[0].Replicas = 1
	})

	// Cached copy lags behind Status().Update() and still has no ActiveSandbox.
	staleMDF := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
		f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
		f.Spec.Mode = workercore.ModelDeploymentForgerModeActive
		f.Spec.Probe.MinActiveRequests = ptr.To[int32](0)
		f.Status.Binding = &workercore.ModelDeploymentForgerBindingStatus{
			TargetUID: string(md.UID),
		}
	})

	sandboxName := "qwen-decode-forger-decode-g2-abcd1234"
	liveMDF := staleMDF.DeepCopy()
	liveMDF.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
		Name:             "decode",
		Phase:            workercore.ModelDeploymentForgerRolePhaseForging,
		ActiveGeneration: 2,
		ActiveSandbox: &workercore.ModelDeploymentForgerSandboxStatus{
			PodName:   sandboxName,
			PodUID:    "sandbox-g2-uid",
			StartedAt: ptr.To(meta.NewTime(now.Add(-5 * time.Second))),
		},
	}}

	sandboxPod := &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Namespace: md.Namespace,
			Name:      sandboxName,
			UID:       "sandbox-g2-uid",
			Labels: map[string]string{
				modelforger.SandboxLabelName:       "model-deployment-forger",
				modelforger.SandboxLabelInstance:   liveMDF.Name,
				modelforger.SandboxLabelRole:       "decode",
				modelforger.SandboxLabelGeneration: "2",
			},
		},
		Status: core.PodStatus{Phase: core.PodPending},
	}

	// liveClient holds the true API server state; cachedClient serves staleMDF on Get
	// to simulate informer cache lag when the new sandbox Pod watch fires immediately.
	liveClient := newForgerTestFakeClient(node0, md, liveMDF, sandboxPod)
	cachedClient := interceptor.NewClient(liveClient.(ctrlcli.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c ctrlcli.WithWatch, key ctrlcli.ObjectKey, obj ctrlcli.Object, opts ...ctrlcli.GetOption) error {
			if dst, ok := obj.(*workercore.ModelDeploymentForger); ok && key == ctrlcli.ObjectKeyFromObject(liveMDF) {
				staleMDF.DeepCopyInto(dst)
				return nil
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})

	r := &ModelDeploymentForgerReconciler{
		Client:    cachedClient,
		APIReader: liveClient,
		Recorder:  ctrlrecord.NewFakeRecorder(16),
		Now:       func() time.Time { return now },
	}

	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(liveMDF)})
	require.NoError(t, err)

	var gotPod core.Pod
	require.NoError(t, liveClient.Get(context.Background(), ctrlcli.ObjectKeyFromObject(sandboxPod), &gotPod),
		"freshly created ForgeSandbox Pod must not be swept when informer cache lags behind APIReader")

	var gotMDF workercore.ModelDeploymentForger
	require.NoError(t, liveClient.Get(context.Background(), ctrlcli.ObjectKeyFromObject(liveMDF), &gotMDF))
	rs := findForgerRoleStatus(&gotMDF, "decode")
	require.NotNil(t, rs)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseForging, rs.Phase)
	require.NotNil(t, rs.ActiveSandbox)
	assert.Equal(t, sandboxName, rs.ActiveSandbox.PodName)
}

// forgeStateSandbox is a Shadow-mode forger with the state output on and a sandbox in flight on
// node-0 whose verifier fails. A test mutates the fixture to choose the branch under test.
type forgeStateSandbox struct {
	md  *workercore.ModelDeployment
	mdf *workercore.ModelDeploymentForger
	cm  *core.ConfigMap
	pod *core.Pod
}

var forgerTestStateDigest = "sha256:" + strings.Repeat("e", 64)

func newForgeStateSandbox(t *testing.T, mutate func(*forgeStateSandbox)) *forgeStateSandbox {
	t.Helper()
	started := meta.NewTime(time.Date(2026, 11, 27, 14, 0, 0, 0, time.UTC).Add(-30 * time.Second))
	fx := &forgeStateSandbox{md: newForgerTestDeployment()}
	fx.mdf = newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
		f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
		f.Spec.Mode = workercore.ModelDeploymentForgerModeShadow
		f.Spec.Sandbox.StateOutput = &workercore.ModelDeploymentForgerSandboxStateOutput{Enabled: true}
	})
	cm, _, err := modelforger.BuildInputConfigMap(modelforger.InputConfigMapSpec{
		Forger:     fx.mdf,
		Name:       "qwen-decode-forger-decode-gen-1-input",
		RoleName:   "decode",
		Generation: 1,
		Request: modelforger.ForgeRequest{
			SchemaVersion:    modelforger.ForgeRequestSchemaVersion,
			Engine:           "vLLM",
			EngineVersion:    "0.19.0",
			Manufacturer:     nodefeature.ManufacturerNVIDIA,
			Architecture:     "sm_90a",
			TargetKernelKeys: []string{buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)},
			MinSpeedupRatio:  1.05,
			Atol:             1e-2,
			Rtol:             1e-2,
		},
	})
	require.NoError(t, err)
	fx.cm = cm
	fx.pod = &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Namespace: "team-a",
			Name:      "qwen-decode-forger-decode-gen-1-sandbox",
			UID:       "sb-state-uid",
		},
		Spec: core.PodSpec{NodeName: "node-0"},
		Status: core.PodStatus{
			Phase: core.PodRunning,
			InitContainerStatuses: []core.ContainerStatus{
				{Name: modelforger.RunnerContainerName, State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 0}}},
				{Name: modelforger.VerifierContainerName, State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 2, Message: "atol exceeded"}}},
			},
		},
	}
	fx.mdf.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
		Name:             "decode",
		Phase:            workercore.ModelDeploymentForgerRolePhaseForging,
		ActiveGeneration: 1,
		ActiveSandbox: &workercore.ModelDeploymentForgerSandboxStatus{
			PodName:       fx.pod.Name,
			PodUID:        string(fx.pod.UID),
			NodeName:      "node-0",
			ConfigMapName: cm.Name,
			StartedAt:     &started,
		},
	}}
	if mutate != nil {
		mutate(fx)
	}
	return fx
}

func (fx *forgeStateSandbox) setRunner(exitCode int32) {
	fx.pod.Status.InitContainerStatuses[0].State = core.ContainerState{
		Terminated: &core.ContainerStateTerminated{ExitCode: exitCode, Message: "runner reason"},
	}
}

func (fx *forgeStateSandbox) setVerifierRunning() {
	fx.pod.Status.InitContainerStatuses[1].State = core.ContainerState{Running: &core.ContainerStateRunning{}}
}

// recordingIngestClient answers each ingest by request kind and logs every request it receives.
type recordingIngestClient struct {
	mu       sync.Mutex
	requests []modelstore.IngestTreeRequest
	answers  map[string]func(modelstore.IngestTreeRequest) (*modelstore.IngestTreeResponse, error)
}

func (c *recordingIngestClient) IngestTree(
	_ context.Context, _ string, _ int, req modelstore.IngestTreeRequest,
) (*modelstore.IngestTreeResponse, error) {
	c.mu.Lock()
	c.requests = append(c.requests, req)
	answer := c.answers[req.Kind]
	c.mu.Unlock()
	if answer == nil {
		return nil, errors.New("no answer for kind " + req.Kind)
	}
	return answer(req)
}

func (c *recordingIngestClient) answer(
	kind string, resp *modelstore.IngestTreeResponse, err error,
) {
	if c.answers == nil {
		c.answers = make(map[string]func(modelstore.IngestTreeRequest) (*modelstore.IngestTreeResponse, error))
	}
	c.answers[kind] = func(modelstore.IngestTreeRequest) (*modelstore.IngestTreeResponse, error) { return resp, err }
}

func (c *recordingIngestClient) callsOf(kind string) []modelstore.IngestTreeRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []modelstore.IngestTreeRequest
	for i := range c.requests {
		if c.requests[i].Kind == kind {
			out = append(out, c.requests[i])
		}
	}
	return out
}

func forgeStateAnswer(digest, profile string) *modelstore.IngestTreeResponse {
	return &modelstore.IngestTreeResponse{
		RegistryExportProfile: profile,
		ManifestDigest:        digest,
		SizeBytes:             4096,
		FileCount:             3,
		SeedNode:              "node-0",
	}
}

func kernelAnswer(dispatchDigest string) *modelstore.IngestTreeResponse {
	return &modelstore.IngestTreeResponse{
		ManifestDigest:         "sha256:" + strings.Repeat("b", 64),
		DispatchManifestDigest: dispatchDigest,
		SizeBytes:              8192,
		FileCount:              4,
		SeedNode:               "node-0",
	}
}

func newForgeStateReconciler(
	cli ctrlcli.Client, ingester *recordingIngestClient, now time.Time,
) *ModelDeploymentForgerReconciler {
	return &ModelDeploymentForgerReconciler{
		Client:        cli,
		APIReader:     cli,
		Recorder:      ctrlrecord.NewFakeRecorder(64),
		Now:           func() time.Time { return now },
		OperatorImage: "gpustack/gpustack-operator:test",
		IngestClient:  ingester,
		ResolveSeedEndpoint: func(context.Context, string) (string, int, error) {
			return "10.0.0.1", modelstore.DefaultPluginSecurePort, nil
		},
	}
}

func drainFakeEvents(rec ctrlrecord.EventRecorder) []string {
	fake, ok := rec.(*ctrlrecord.FakeRecorder)
	if !ok {
		return nil
	}
	var out []string
	for {
		select {
		case e := <-fake.Events:
			out = append(out, e)
		default:
			return out
		}
	}
}

func listStateArtifacts(t *testing.T, cli ctrlcli.Client, namespace string) []workercore.ModelDeploymentForgerStateArtifact {
	t.Helper()
	list := new(workercore.ModelDeploymentForgerStateArtifactList)
	require.NoError(t, cli.List(context.Background(), list, ctrlcli.InNamespace(namespace)))
	return list.Items
}

func TestModelDeploymentForger_ForgeStateIngestBeforeCleanup(t *testing.T) {
	now := time.Date(2026, 11, 27, 14, 0, 0, 0, time.UTC)

	cases := []struct {
		name          string
		mutate        func(*forgeStateSandbox)
		podPresent    bool
		wantIngest    bool
		wantPublished bool
		wantSkipped   string
		wantOutcome   workercore.ModelDeploymentForgerGenerationOutcome
		wantReason    string
	}{
		{
			name:        "Pod vanished skips the state",
			podPresent:  false,
			wantSkipped: "SandboxLost",
			wantOutcome: workercore.ModelDeploymentForgerGenerationOutcomeFailed,
			wantReason:  "SandboxLost",
		},
		{
			name: "Pod UID replaced skips the state",
			mutate: func(fx *forgeStateSandbox) {
				fx.pod.UID = "another-uid"
			},
			podPresent:  true,
			wantSkipped: "SandboxUIDMismatch",
			wantOutcome: workercore.ModelDeploymentForgerGenerationOutcomeFailed,
			wantReason:  "SandboxUIDMismatch",
		},
		{
			name: "deadline passed after the runner terminated ingests first, then times out",
			mutate: func(fx *forgeStateSandbox) {
				fx.setVerifierRunning()
				fx.mdf.Spec.Sandbox.ActiveDeadlineSeconds = 60
				started := meta.NewTime(now.Add(-2 * time.Minute))
				fx.mdf.Status.Roles[0].ActiveSandbox.StartedAt = &started
			},
			podPresent:    true,
			wantIngest:    true,
			wantPublished: true,
			wantOutcome:   workercore.ModelDeploymentForgerGenerationOutcomeFailed,
			wantReason:    "SandboxTimeout",
		},
		{
			name:          "runner exit 1 publishes the state before the skip",
			mutate:        func(fx *forgeStateSandbox) { fx.setRunner(1) },
			podPresent:    true,
			wantIngest:    true,
			wantPublished: true,
			wantOutcome:   workercore.ModelDeploymentForgerGenerationOutcomeSkipped,
			wantReason:    forgerReasonRunnerNoKernel,
		},
		{
			name:          "runner exit 2 publishes the state before the misconfigured pause",
			mutate:        func(fx *forgeStateSandbox) { fx.setRunner(2) },
			podPresent:    true,
			wantIngest:    true,
			wantPublished: true,
			wantOutcome:   workercore.ModelDeploymentForgerGenerationOutcomeFailed,
			wantReason:    "RunnerFailed",
		},
		{
			name:          "verifier failure publishes the state and keeps the verdict",
			podPresent:    true,
			wantIngest:    true,
			wantPublished: true,
			wantOutcome:   workercore.ModelDeploymentForgerGenerationOutcomeFailed,
			wantReason:    "VerificationFailed",
		},
		{
			name: "Pod failed before the runner terminated skips the state",
			mutate: func(fx *forgeStateSandbox) {
				fx.pod.Status.Phase = core.PodFailed
				fx.pod.Status.Message = "ephemeral storage evicted"
				fx.pod.Status.InitContainerStatuses = []core.ContainerStatus{
					{Name: modelforger.RunnerContainerName, State: core.ContainerState{Waiting: &core.ContainerStateWaiting{Reason: "PodInitializing"}}},
				}
			},
			podPresent:  true,
			wantSkipped: "SandboxFailed",
			wantOutcome: workercore.ModelDeploymentForgerGenerationOutcomeFailed,
			wantReason:  "SandboxFailed",
		},
		{
			name: "Pod failed after the runner terminated publishes the state first",
			mutate: func(fx *forgeStateSandbox) {
				fx.setVerifierRunning()
				fx.pod.Status.Phase = core.PodFailed
				fx.pod.Status.Message = "ephemeral storage evicted"
			},
			podPresent:    true,
			wantIngest:    true,
			wantPublished: true,
			wantOutcome:   workercore.ModelDeploymentForgerGenerationOutcomeFailed,
			wantReason:    "SandboxFailed",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fx := newForgeStateSandbox(t, tc.mutate)
			objs := []ctrlcli.Object{fx.md, fx.mdf, fx.cm}
			if tc.podPresent {
				objs = append(objs, fx.pod)
			}
			baseCli := newForgerTestFakeClient(objs...)
			ing := &recordingIngestClient{}
			ing.answer(modelstore.IngestKindForgeState, forgeStateAnswer(forgerTestStateDigest, ""), nil)
			ing.answer(modelstore.IngestKindKernel, kernelAnswer("sha256:"+strings.Repeat("d", 64)), nil)

			var stateCallsAtPodDelete atomic.Int32
			cli := interceptor.NewClient(baseCli.(ctrlcli.WithWatch), interceptor.Funcs{
				Delete: func(ctx context.Context, c ctrlcli.WithWatch, obj ctrlcli.Object, opts ...ctrlcli.DeleteOption) error {
					if pod, ok := obj.(*core.Pod); ok && pod.Name == fx.pod.Name {
						stateCallsAtPodDelete.Store(int32(len(ing.callsOf(modelstore.IngestKindForgeState))))
					}
					return c.Delete(ctx, obj, opts...)
				},
			})

			r := newForgeStateReconciler(cli, ing, now)
			req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(fx.mdf)}
			_, err := r.Reconcile(context.Background(), req)
			require.NoError(t, err)

			var got workercore.ModelDeploymentForger
			require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
			rs := findForgerRoleStatus(&got, "decode")
			require.NotNil(t, rs)
			assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
			assert.Nil(t, rs.ActiveSandbox)
			require.Len(t, rs.Generations, 1)
			gen := rs.Generations[0]
			assert.Equal(t, tc.wantOutcome, gen.Outcome)
			assert.Equal(t, tc.wantReason, gen.Reason, "the kernel verdict is unchanged by the state ingest")
			assert.True(t, kerrors.IsNotFound(cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(fx.pod), &core.Pod{})),
				"the sandbox Pod is released once the state outcome is on record")

			stateCalls := ing.callsOf(modelstore.IngestKindForgeState)
			artifacts := listStateArtifacts(t, cli, "team-a")
			events := drainFakeEvents(r.Recorder)
			switch {
			case tc.wantPublished:
				require.Len(t, stateCalls, 1)
				assert.Equal(t, int32(1), stateCallsAtPodDelete.Load(), "the state ingest must precede the Pod delete")
				sent := stateCalls[0]
				assert.Equal(t, "team-a", sent.Namespace)
				assert.Equal(t, fx.mdf.Name, sent.ForgerName)
				assert.Equal(t, string(fx.mdf.UID), sent.ForgerUID)
				assert.Equal(t, fx.pod.Name, sent.PodName)
				assert.Equal(t, "sb-state-uid", sent.PodUID, "the Pod UID is the one model-manager verifies")
				assert.Equal(t, modelstore.IngestKindForgeState, sent.Kind)
				assert.Empty(t, sent.RegistryExportProfile)
				require.Len(t, artifacts, 1)
				require.NotNil(t, rs.ForgeStateRef)
				assert.Equal(t, artifacts[0].Name, rs.ForgeStateRef.Name)
				assert.Equal(t, forgerTestStateDigest, rs.ForgeStateRef.Digest)
				assert.Equal(t, int64(1), rs.ForgeStateRef.Generation)
				wantPrefix := "[forgeState=ForgeStatePublished artifact=" + artifacts[0].Name + "] "
				assert.True(t, strings.HasPrefix(gen.Message, wantPrefix), "generation message %q", gen.Message)
				assert.Contains(t, strings.Join(events, "\n"), "ForgeStatePublished")
			case tc.wantSkipped != "":
				assert.Empty(t, stateCalls)
				assert.Empty(t, artifacts)
				assert.Nil(t, rs.ForgeStateRef)
				wantPrefix := "[forgeState=ForgeStateSkipped reason=" + tc.wantSkipped + "] "
				assert.True(t, strings.HasPrefix(gen.Message, wantPrefix), "generation message %q", gen.Message)
				assert.Contains(t, strings.Join(events, "\n"), "ForgeStateSkipped")
			default:
				t.Fatalf("the case must expect a published or a skipped state")
			}
			assert.Empty(t, ing.callsOf(modelstore.IngestKindKernel), "a failing generation never reaches the kernel ingest")
		})
	}
}

func TestModelDeploymentForger_ForgeStateResumeAfterRestartIngestsOnce(t *testing.T) {
	now := time.Date(2026, 11, 27, 14, 0, 0, 0, time.UTC)
	fx := newForgeStateSandbox(t, func(fx *forgeStateSandbox) {
		fx.pod.Status.InitContainerStatuses[1].State = core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 0}}
	})
	cli := newForgerTestFakeClient(fx.md, fx.mdf, fx.cm, fx.pod)
	ing := &recordingIngestClient{}
	ing.answer(modelstore.IngestKindForgeState, forgeStateAnswer(forgerTestStateDigest, ""), nil)
	// The kernel ingest fails on the first pass, which stands in for a crash before it ran.
	ing.answer(modelstore.IngestKindKernel, nil, &modelforger.IngestError{
		StatusCode: http.StatusServiceUnavailable,
		Reason:     "NotReady",
		Err:        modelforger.ErrIngestServerError,
	})
	req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(fx.mdf)}

	r1 := newForgeStateReconciler(cli, ing, now)
	_, err := r1.Reconcile(context.Background(), req)
	require.NoError(t, err)

	var after1 workercore.ModelDeploymentForger
	require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &after1))
	rs1 := findForgerRoleStatus(&after1, "decode")
	require.NotNil(t, rs1)
	require.NotNil(t, rs1.ForgeStateRef, "the reference is on disk before the kernel ingest")
	assert.Equal(t, forgerTestStateDigest, rs1.ForgeStateRef.Digest)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhasePublishing, rs1.Phase)
	require.NotNil(t, rs1.ActiveSandbox, "the sandbox stays until the kernel ingest is tried")
	require.Len(t, listStateArtifacts(t, cli, "team-a"), 1)
	assert.Len(t, ing.callsOf(modelstore.IngestKindForgeState), 1)
	assert.Contains(t, strings.Join(drainFakeEvents(r1.Recorder), "\n"), "ForgeStatePublished")

	// The worker restarts: a fresh reconciler with no memory of the first pass resumes from status.
	ing.answer(modelstore.IngestKindKernel, kernelAnswer("sha256:"+strings.Repeat("d", 64)), nil)
	r2 := newForgeStateReconciler(cli, ing, now.Add(5*time.Second))
	_, err = r2.Reconcile(context.Background(), req)
	require.NoError(t, err)

	var after2 workercore.ModelDeploymentForger
	require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &after2))
	rs2 := findForgerRoleStatus(&after2, "decode")
	require.NotNil(t, rs2)
	assert.Len(t, ing.callsOf(modelstore.IngestKindForgeState), 1, "the resume must not ingest the state again")
	assert.Len(t, ing.callsOf(modelstore.IngestKindKernel), 2)
	assert.Len(t, listStateArtifacts(t, cli, "team-a"), 1, "the resume must not create a second artifact")
	assert.Equal(t, rs1.ForgeStateRef, rs2.ForgeStateRef)
	var mka workercore.ModelKernelArtifact
	assert.NoError(t, cli.Get(context.Background(),
		ctrlcli.ObjectKey{Namespace: "team-a", Name: "qwen-decode-forger-decode-gen-1"}, &mka),
		"the kernel ingest proceeds after the resume")
	assert.NotContains(t, strings.Join(drainFakeEvents(r2.Recorder), "\n"), "ForgeStatePublished",
		"the published Event is not repeated on resume")
}

func TestMountForgerPreviousStateGuardsRunnerContainer(t *testing.T) {
	now := time.Date(2026, 11, 27, 15, 0, 0, 0, time.UTC)
	mdf := newTestModelDeploymentForger()
	artifact := newNodeStoreStateArtifact("qwen-decode-forger-decode-state-gen-1", mdf, 1)
	artifact.Status.Resolved = &workercore.ModelArtifactResolved{
		ManifestDigest: forgerTestStateDigest, ResolvedTime: meta.NewTime(now),
	}
	wantMount := core.VolumeMount{
		Name: forgerPreviousStateVolumeName, MountPath: forgerPreviousStateMountPath, ReadOnly: true,
	}

	// A Pod without the forge-runner init container mounts nothing at all: no dangling volume.
	noRunner := &core.Pod{Spec: core.PodSpec{
		InitContainers: []core.Container{{Name: modelforger.VerifierContainerName}},
	}}
	assert.False(t, mountForgerPreviousState(noRunner, artifact), "the mount reports the missing runner")
	assert.Empty(t, noRunner.Spec.Volumes, "no volume is appended without the runner")
	assert.NotContains(t, noRunner.Spec.InitContainers[0].VolumeMounts, wantMount)

	// A Pod with the runner gets the volume, the runner-only mount, and GPUSTACK_FORGE_PREVIOUS_STATE_DIR updated in place.
	runner := &core.Pod{Spec: core.PodSpec{
		InitContainers: []core.Container{
			{
				Name: modelforger.RunnerContainerName,
				Env:  []core.EnvVar{{Name: modelforger.EnvForgePreviousStateDir, Value: ""}},
			},
			{Name: modelforger.VerifierContainerName},
		},
	}}
	assert.True(t, mountForgerPreviousState(runner, artifact), "the mount reports success")
	require.Len(t, runner.Spec.Volumes, 1)
	assert.Equal(t, forgerPreviousStateVolumeName, runner.Spec.Volumes[0].Name)
	assert.Contains(t, runner.Spec.InitContainers[0].VolumeMounts, wantMount, "the runner reads the previous state")
	assert.Equal(t, []core.EnvVar{{Name: modelforger.EnvForgePreviousStateDir, Value: forgerPreviousStateMountPath}},
		runner.Spec.InitContainers[0].Env)
	assert.NotContains(t, runner.Spec.InitContainers[1].VolumeMounts, wantMount, "the verifier never sees it")
	assert.Empty(t, runner.Spec.InitContainers[1].Env)
}

func TestModelDeploymentForger_ForgeStatePublishNeedsNoRefetch(t *testing.T) {
	now := time.Date(2026, 11, 27, 14, 0, 0, 0, time.UTC)
	fx := newForgeStateSandbox(t, nil)
	baseCli := newForgerTestFakeClient(fx.md, fx.mdf, fx.cm, fx.pod)
	var stateArtifactGets atomic.Int32
	cli := interceptor.NewClient(baseCli.(ctrlcli.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c ctrlcli.WithWatch, key ctrlcli.ObjectKey, obj ctrlcli.Object, opts ...ctrlcli.GetOption) error {
			if _, ok := obj.(*workercore.ModelDeploymentForgerStateArtifact); ok {
				stateArtifactGets.Add(1)
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	ing := &recordingIngestClient{}
	ing.answer(modelstore.IngestKindForgeState, forgeStateAnswer(forgerTestStateDigest, ""), nil)
	r := newForgeStateReconciler(cli, ing, now)
	req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(fx.mdf)}

	_, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)

	assert.Equal(t, int32(1), stateArtifactGets.Load(),
		"publish checks once before IngestTree for crash-recovery adoption and never re-Gets after Create")
	require.Len(t, listStateArtifacts(t, cli, "team-a"), 1)
	var got workercore.ModelDeploymentForger
	require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
	rs := findForgerRoleStatus(&got, "decode")
	require.NotNil(t, rs)
	require.NotNil(t, rs.ForgeStateRef, "the reference is written from the created artifact")
	assert.Equal(t, forgerTestStateDigest, rs.ForgeStateRef.Digest)
}

func TestForgerStateArtifactNames(t *testing.T) {
	assert.Equal(t, "qwen-decode-state-gen-3", forgerStateArtifactName("qwen", "decode", 3))
	assert.Equal(t, "qwen-decode-gen-3", forgerArtifactName("qwen", "decode", 3))

	gen, ok := parseForgerStateArtifactGeneration("qwen", "decode", "qwen-decode-state-gen-3")
	require.True(t, ok)
	assert.Equal(t, int64(3), gen)
	_, ok = parseForgerStateArtifactGeneration("qwen", "decode", "qwen-decode-gen-3")
	assert.False(t, ok, "a kernel artifact name is not a state artifact name")
	_, ok = parseForgerArtifactGeneration("qwen", "decode", "qwen-decode-state-gen-3")
	assert.False(t, ok, "a state artifact name is not a kernel artifact name")

	long := strings.Repeat("f", 200) + "-" + strings.Repeat("r", 60)
	name := forgerStateArtifactName(long, strings.Repeat("x", 60), 12)
	assert.LessOrEqual(t, len(name), 253)
	gen, ok = parseForgerStateArtifactGeneration(long, strings.Repeat("x", 60), name)
	require.True(t, ok)
	assert.Equal(t, int64(12), gen)
}

func TestModelDeploymentForger_NextGenerationCountsStateArtifacts(t *testing.T) {
	mdf := newTestModelDeploymentForger()
	cli := newForgerTestFakeClient(
		mdf,
		newNodeStoreStateArtifact("qwen-decode-forger-decode-gen-4", mdf, 4),
		newNodeStoreStateArtifact("qwen-decode-forger-decode-state-gen-6", mdf, 6),
		newNodeStoreStateArtifact("qwen-decode-forger-prefill-state-gen-9", mdf, 9),
	)
	r := &ModelDeploymentForgerReconciler{Client: cli, APIReader: cli}
	gen, err := r.nextGenerationNumber(context.Background(), mdf, "decode", &workercore.ModelDeploymentForgerRoleStatus{})
	require.NoError(t, err)
	assert.Equal(t, int64(7), gen, "a generation whose kernel failed verification still consumes its number")
}

func newNodeStoreStateArtifact(name string, mdf *workercore.ModelDeploymentForger, generation int64) *workercore.ModelDeploymentForgerStateArtifact {
	role := "decode"
	if strings.Contains(name, "-prefill-") {
		role = "prefill"
	}
	return &workercore.ModelDeploymentForgerStateArtifact{
		ObjectMeta: meta.ObjectMeta{
			Namespace:       mdf.Namespace,
			Name:            name,
			Generation:      1,
			Labels:          forgerArtifactLabels(mdf.Name, role, generation),
			OwnerReferences: []meta.OwnerReference{forgerControllerOwnerReference(mdf)},
		},
		Spec: workercore.ModelDeploymentForgerStateArtifactSpec{
			Source: workercore.ModelDeploymentForgerStateArtifactSource{
				NodeStore: &workercore.ModelDeploymentForgerStateArtifactNodeStoreSource{
					ManifestDigest: "sha256:" + strings.Repeat("e", 64),
					SeedNode:       "node-0",
				},
			},
			ForgerRef: workercore.ModelDeploymentForgerStateArtifactForgerReference{
				Name: mdf.Name,
				UID:  string(mdf.UID),
			},
			Role:       role,
			Generation: generation,
			Compatibility: workercore.ModelDeploymentForgerStateArtifactCompatibility{
				Engine: "vLLM", EngineVersion: "0.19.0", Manufacturer: "nvidia", Architecture: "sm_90a",
			},
		},
	}
}

func TestModelDeploymentForger_ForgeStateMountDecision(t *testing.T) {
	now := time.Date(2026, 11, 27, 15, 0, 0, 0, time.UTC)
	stateDigest := forgerTestStateDigest

	mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
		f.Spec.Sandbox.StateOutput = &workercore.ModelDeploymentForgerSandboxStateOutput{Enabled: true}
	})
	artifact := newNodeStoreStateArtifact("qwen-decode-forger-decode-state-gen-1", mdf, 1)
	artifact.UID = "sa-uid-1"
	ModelDeploymentForgerStateArtifactConditionResolved.True(artifact,
		workercore.ModelDeploymentForgerStateArtifactReasonResolved, "ready")
	artifact.Status.Resolved = &workercore.ModelArtifactResolved{
		ManifestDigest: stateDigest, ResolvedTime: meta.NewTime(now), LastValidatedTime: ptr.To(meta.NewTime(now)),
	}

	// The sandbox's nodeSelector is the hardware's selector, taken from the pool node's labels.
	hw := modelkernelkey.ExtractNodeHardwareFromNode(newForgerTestNode("node-0"))[0]
	outsideNode := &core.Node{ObjectMeta: meta.ObjectMeta{
		Name: "cpu-node", Labels: map[string]string{"kubernetes.io/hostname": "cpu-node"},
	}}
	store := func(node string, peerSync bool, ready ...bool) *workercore.NodeModelStore {
		nms := &workercore.NodeModelStore{
			ObjectMeta: meta.ObjectMeta{Name: node},
			Spec:       workercore.NodeModelStoreSpec{PeerSyncEnabled: ptr.To(peerSync)},
		}
		if len(ready) > 0 && ready[0] {
			nms.Status.Models = []workercore.NodeModelStoreModel{{
				Digest: stateDigest, State: workercore.NodeModelStoreModelStateReady,
				Source: workercore.NodeModelStoreModelSourceForge,
			}}
		}
		return nms
	}
	md := newForgerTestDeployment()
	newPod := func() *core.Pod {
		return &core.Pod{Spec: core.PodSpec{
			InitContainers: []core.Container{
				{
					Name: modelforger.RunnerContainerName,
					Env:  []core.EnvVar{{Name: modelforger.EnvForgePreviousStateDir, Value: ""}},
				},
				{Name: modelforger.VerifierContainerName},
			},
			Containers: []core.Container{{Name: modelforger.HoldContainerName}},
		}}
	}
	ref := &workercore.ModelDeploymentForgerStateRef{Name: artifact.Name, Digest: stateDigest, Generation: 1}

	cases := []struct {
		name           string
		stateOutput    bool
		dropRunner     bool
		normEngineVer  string
		ref            *workercore.ModelDeploymentForgerStateRef
		objects        []ctrlcli.Object
		wantClause     string
		wantMount      bool
		wantPinnedNode string
	}{
		{
			name:           "state output off still mounts a served reference",
			stateOutput:    false,
			ref:            ref,
			wantMount:      true,
			wantPinnedNode: "node-0",
			objects:        []ctrlcli.Object{artifact, newForgerTestNode("node-0"), store("node-0", false, true)},
		},
		{
			name:        "no reference and no state output records nothing",
			stateOutput: false,
			objects:     []ctrlcli.Object{artifact, newForgerTestNode("node-0"), store("node-0", false, true)},
		},
		{
			name:        "no reference is a cold start",
			stateOutput: true,
			objects:     []ctrlcli.Object{newForgerTestNode("node-0"), store("node-0", false)},
			wantClause:  "[previousState=ColdStart]",
		},
		{
			name:        "a missing artifact withholds the mount",
			stateOutput: true,
			ref:         ref,
			objects:     []ctrlcli.Object{newForgerTestNode("node-0"), store("node-0", false, true)},
			wantClause:  "[previousState=Unavailable reason=ArtifactNotFound]",
		},
		{
			name:        "an unresolved artifact withholds the mount",
			stateOutput: true, ref: ref,
			objects: []ctrlcli.Object{
				func() *workercore.ModelDeploymentForgerStateArtifact {
					a := newNodeStoreStateArtifact(artifact.Name, mdf, 1)
					a.UID = artifact.UID
					return a
				}(),
				newForgerTestNode("node-0"), store("node-0", false, true),
			},
			wantClause: "[previousState=Unavailable reason=ArtifactNotResolved]",
		},
		{
			name:          "engine version upgrade cold-starts cleanly without warning",
			stateOutput:   true,
			normEngineVer: "0.20",
			ref:           ref,
			objects:       []ctrlcli.Object{artifact, newForgerTestNode("node-0"), store("node-0", false, true)},
			wantClause:    "[previousState=ColdStart]",
		},
		{
			name:        "architecture mismatch cold-starts cleanly without warning",
			stateOutput: true,
			ref:         ref,
			objects: []ctrlcli.Object{
				func() *workercore.ModelDeploymentForgerStateArtifact {
					a := artifact.DeepCopy()
					a.Spec.Compatibility.Architecture = "sm_80"
					return a
				}(),
				newForgerTestNode("node-0"), store("node-0", false, true),
			},
			wantClause: "[previousState=ColdStart]",
		},
		{
			name:        "a sandbox without the forge-runner init container withholds the mount",
			stateOutput: true,
			dropRunner:  true,
			ref:         ref,
			objects:     []ctrlcli.Object{artifact, newForgerTestNode("node-0"), store("node-0", false, true)},
			wantClause:  "[previousState=Unavailable reason=RunnerMissing]",
		},
		{
			name:           "a one-node pool serving the digest mounts with Peer Sync off and pins seedNode",
			stateOutput:    true,
			ref:            ref,
			wantMount:      true,
			wantPinnedNode: "node-0",
			objects:        []ctrlcli.Object{artifact, newForgerTestNode("node-0"), store("node-0", false, true)},
		},
		{
			name:           "a second pool node without the digest and Peer Sync off pins seedNode when seedNode holds Ready",
			stateOutput:    true,
			ref:            ref,
			wantMount:      true,
			wantPinnedNode: "node-0",
			objects:        []ctrlcli.Object{artifact, newForgerTestNode("node-0"), newForgerTestNode("node-1"), store("node-0", false, true), store("node-1", false)},
		},
		{
			name:        "a pool node without the digest and Peer Sync off withholds when seedNode lacks Ready",
			stateOutput: true,
			ref:         ref,
			objects:     []ctrlcli.Object{artifact, newForgerTestNode("node-1"), newForgerTestNode("node-2"), store("node-2", false, true), store("node-1", false)},
			wantClause:  "[previousState=Unavailable reason=PeerSyncDisabled node=node-1]",
		},
		{
			name:        "a second pool node with Peer Sync on mounts without pinning hostname",
			stateOutput: true, ref: ref, wantMount: true,
			objects: []ctrlcli.Object{artifact, newForgerTestNode("node-0"), newForgerTestNode("node-1"), store("node-0", false, true), store("node-1", true)},
		},
		{
			name:        "a pool node without a NodeModelStore withholds",
			stateOutput: true, ref: ref,
			objects:    []ctrlcli.Object{artifact, newForgerTestNode("node-0"), newForgerTestNode("node-1"), store("node-0", false, true)},
			wantClause: "[previousState=Unavailable reason=NoNodeModelStore node=node-1]",
		},
		{
			name:           "an unregistered or deleting node in the pool is ignored",
			stateOutput:    true,
			ref:            ref,
			wantMount:      true,
			wantPinnedNode: "node-0",
			objects: []ctrlcli.Object{
				artifact,
				newForgerTestNode("node-0"),
				func() *core.Node {
					n := newForgerTestNode("node-unregistered")
					delete(n.Labels, ModelManagerRegisteredLabel)
					return n
				}(),
				func() *core.Node {
					n := newForgerTestNode("node-deleting")
					delTS := meta.NewTime(now)
					n.DeletionTimestamp = &delTS
					n.Finalizers = []string{"kubernetes"}
					return n
				}(),
				store("node-0", false, true),
			},
		},
		{
			name:           "a node outside the pool does not withhold",
			stateOutput:    true,
			ref:            ref,
			wantMount:      true,
			wantPinnedNode: "node-0",
			objects:        []ctrlcli.Object{artifact, newForgerTestNode("node-0"), outsideNode, store("node-0", false, true)},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := mdf.DeepCopy()
			if !tc.stateOutput {
				f.Spec.Sandbox.StateOutput.Enabled = false
			}
			cli := newForgerTestFakeClient(append([]ctrlcli.Object{f, md}, tc.objects...)...)
			r := newForgeStateReconciler(cli, &recordingIngestClient{}, now)
			rs := &workercore.ModelDeploymentForgerRoleStatus{Name: "decode", ActiveGeneration: 2, ForgeStateRef: tc.ref}
			pod := newPod()
			if tc.dropRunner {
				pod.Spec.InitContainers = pod.Spec.InitContainers[1:]
			}
			normVer := tc.normEngineVer
			if normVer == "" {
				normVer = "0.19"
			}

			stateRes := r.resolveForgeStateForLaunch(context.Background(), f, md, &md.Spec.Roles[0], rs, hw, normVer)
			clause := r.commitForgeStateMount(f, rs, pod, stateRes)
			assert.Equal(t, tc.wantClause, clause)
			if tc.wantClause == "[previousState=ColdStart]" {
				assert.Empty(t, drainFakeEvents(r.Recorder), "a ColdStart never emits a warning Event")
			}

			var previous []core.Volume
			for i := range pod.Spec.Volumes {
				if pod.Spec.Volumes[i].Name == forgerPreviousStateVolumeName {
					previous = append(previous, pod.Spec.Volumes[i])
				}
			}
			if !tc.wantMount {
				assert.Empty(t, previous)
				assert.Empty(t, pod.Spec.NodeSelector[core.LabelHostname])
				for _, c := range append(pod.Spec.InitContainers, pod.Spec.Containers...) {
					assert.NotContains(t, c.VolumeMounts, core.VolumeMount{Name: forgerPreviousStateVolumeName})
				}
				return
			}
			require.Len(t, previous, 1)
			assert.Equal(t, tc.wantPinnedNode, pod.Spec.NodeSelector[core.LabelHostname])
			csi := previous[0].CSI
			require.NotNil(t, csi)
			assert.Equal(t, modelstore.DriverName, csi.Driver)
			require.NotNil(t, csi.ReadOnly)
			assert.True(t, *csi.ReadOnly)
			assert.Equal(t, map[string]string{
				modelstore.VolumeAttrArtifactKind:   modelstore.ArtifactKindForgeState,
				modelstore.VolumeAttrArtifact:       artifact.Name,
				modelstore.VolumeAttrArtifactUID:    string(artifact.UID),
				modelstore.VolumeAttrManifestDigest: stateDigest,
			}, csi.VolumeAttributes)
			wantMount := core.VolumeMount{
				Name: forgerPreviousStateVolumeName, MountPath: forgerPreviousStateMountPath, ReadOnly: true,
			}
			assert.Contains(t, pod.Spec.InitContainers[0].VolumeMounts, wantMount, "the runner reads the previous state")
			assert.Equal(t, []core.EnvVar{{Name: modelforger.EnvForgePreviousStateDir, Value: forgerPreviousStateMountPath}},
				pod.Spec.InitContainers[0].Env)
			assert.NotContains(t, pod.Spec.InitContainers[1].VolumeMounts, wantMount, "the verifier never sees it")
			assert.NotContains(t, pod.Spec.Containers[0].VolumeMounts, wantMount, "the hold container never sees it")
			assert.NotEqual(t, modelforger.StateMountPath, forgerPreviousStateMountPath,
				"the previous state is not the runner's writable state output")
		})
	}
}

func TestModelDeploymentForger_ForgeStateMountScopesNodeListToPool(t *testing.T) {
	now := time.Date(2026, 11, 27, 15, 0, 0, 0, time.UTC)
	stateDigest := forgerTestStateDigest

	mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
		f.Spec.Sandbox.StateOutput = &workercore.ModelDeploymentForgerSandboxStateOutput{Enabled: true}
	})
	artifact := newNodeStoreStateArtifact("qwen-decode-forger-decode-state-gen-1", mdf, 1)
	artifact.UID = "sa-uid-1"
	ModelDeploymentForgerStateArtifactConditionResolved.True(artifact,
		workercore.ModelDeploymentForgerStateArtifactReasonResolved, "ready")
	artifact.Status.Resolved = &workercore.ModelArtifactResolved{
		ManifestDigest: stateDigest, ResolvedTime: meta.NewTime(now), LastValidatedTime: ptr.To(meta.NewTime(now)),
	}

	// The sandbox's nodeSelector is the hardware's selector, taken from the pool node's labels.
	hw := modelkernelkey.ExtractNodeHardwareFromNode(newForgerTestNode("node-0"))[0]
	// cpuNode carries no accelerator labels and its store holds neither the digest nor Peer Sync:
	// a pool-wide Node List would withhold the mount on it.
	cpuNode := &core.Node{ObjectMeta: meta.ObjectMeta{
		Name: "cpu-node", Labels: map[string]string{"kubernetes.io/hostname": "cpu-node"},
	}}
	poolStore := &workercore.NodeModelStore{
		ObjectMeta: meta.ObjectMeta{Name: "node-0"},
		Status: workercore.NodeModelStoreStatus{Models: []workercore.NodeModelStoreModel{{
			Digest: stateDigest, State: workercore.NodeModelStoreModelStateReady,
			Source: workercore.NodeModelStoreModelSourceForge,
		}}},
	}
	cpuStore := &workercore.NodeModelStore{ObjectMeta: meta.ObjectMeta{Name: "cpu-node"}}

	md := newForgerTestDeployment()
	var nodeSelector atomic.Value
	baseCli := newForgerTestFakeClient(mdf, md, artifact, newForgerTestNode("node-0"), cpuNode, poolStore, cpuStore)
	cli := interceptor.NewClient(baseCli.(ctrlcli.WithWatch), interceptor.Funcs{
		List: func(ctx context.Context, c ctrlcli.WithWatch, list ctrlcli.ObjectList, opts ...ctrlcli.ListOption) error {
			if _, ok := list.(*core.NodeList); ok {
				var lo ctrlcli.ListOptions
				for _, o := range opts {
					o.ApplyToList(&lo)
				}
				if lo.LabelSelector != nil {
					nodeSelector.Store(lo.LabelSelector)
				}
			}
			return c.List(ctx, list, opts...)
		},
	})
	r := newForgeStateReconciler(cli, &recordingIngestClient{}, now)
	rs := &workercore.ModelDeploymentForgerRoleStatus{
		Name: "decode", ActiveGeneration: 2,
		ForgeStateRef: &workercore.ModelDeploymentForgerStateRef{Name: artifact.Name, Digest: stateDigest, Generation: 1},
	}
	pod := &core.Pod{Spec: core.PodSpec{
		InitContainers: []core.Container{{Name: modelforger.RunnerContainerName}},
	}}

	stateRes := r.resolveForgeStateForLaunch(context.Background(), mdf, md, &md.Spec.Roles[0], rs, hw, "0.19")
	clause := r.commitForgeStateMount(mdf, rs, pod, stateRes)
	assert.Equal(t, "", clause, "a node outside the pool never withholds the mount")

	sel, ok := nodeSelector.Load().(labels.Selector)
	require.True(t, ok, "the Node List is scoped to the hardware selector instead of listing every Node")
	assert.Equal(t, labels.SelectorFromSet(hw.SelectorLabels), sel,
		"the Node List is scoped to the hardware selector instead of listing every Node")
}

func TestModelDeploymentForger_ForgeStatePins(t *testing.T) {
	now := time.Date(2026, 11, 27, 15, 0, 0, 0, time.UTC)
	mdf := newTestModelDeploymentForger()
	referenced := newNodeStoreStateArtifact("qwen-decode-forger-decode-state-gen-2", mdf, 2)
	referenced.Spec.Source.NodeStore.ManifestDigest = "sha256:" + strings.Repeat("f", 64)
	unreferenced := newNodeStoreStateArtifact("qwen-decode-forger-decode-state-gen-1", mdf, 1)
	referencedDigest := referenced.Spec.Source.NodeStore.ManifestDigest
	mdf.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
		Name: "decode",
		ForgeStateRef: &workercore.ModelDeploymentForgerStateRef{
			Name: referenced.Name, Digest: referencedDigest, Generation: 2,
		},
	}}
	nms0 := &workercore.NodeModelStore{ObjectMeta: meta.ObjectMeta{Name: "node-0"}}
	nms1 := &workercore.NodeModelStore{ObjectMeta: meta.ObjectMeta{Name: "node-1"}}
	cli := newForgerTestFakeClient(mdf, referenced, unreferenced, nms0, nms1)
	pf := &ModelPrefetchReconciler{Client: cli, Recorder: ctrlrecord.NewFakeRecorder(32), Now: func() time.Time { return now }}
	ctx := context.Background()

	require.NoError(t, pf.recomputePinned(ctx))
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(nms0), nms0))
	assert.Equal(t, []string{referencedDigest}, nms0.Spec.Pinned,
		"only the referenced state is pinned, on its seed node")
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(nms1), nms1))
	assert.Empty(t, nms1.Spec.Pinned)

	// A resolved artifact whose seed node lost the digest is not pinned; a ready copy restores it.
	referenced.Status.Resolved = &workercore.ModelArtifactResolved{ManifestDigest: referencedDigest, ResolvedTime: meta.NewTime(now)}
	require.NoError(t, cli.Status().Update(ctx, referenced))
	require.NoError(t, pf.recomputePinned(ctx))
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(nms0), nms0))
	assert.Empty(t, nms0.Spec.Pinned)

	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(nms0), nms0))
	nms0.Status.Models = []workercore.NodeModelStoreModel{{
		Digest: referencedDigest, State: workercore.NodeModelStoreModelStateReady,
		Source: workercore.NodeModelStoreModelSourceForge,
	}}
	require.NoError(t, cli.Status().Update(ctx, nms0))
	require.NoError(t, pf.recomputePinned(ctx))
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(nms0), nms0))
	assert.Equal(t, []string{referencedDigest}, nms0.Spec.Pinned)

	// Dropping the reference lifts the pin at the next recompute.
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(mdf), mdf))
	mdf.Status.Roles[0].ForgeStateRef = nil
	require.NoError(t, cli.Status().Update(ctx, mdf))
	require.NoError(t, pf.recomputePinned(ctx))
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(nms0), nms0))
	assert.Empty(t, nms0.Spec.Pinned)
}

func TestModelDeploymentForger_ForgeStatePrune(t *testing.T) {
	mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
		f.Spec.Rollout.MaxRetainedGenerations = 2
	})
	md := newForgerTestDeployment()
	kernel := func(gen int64) *workercore.ModelKernelArtifact {
		return newNodeStoreKernelArtifact(
			fmt.Sprintf("qwen-decode-forger-decode-gen-%d", gen), "team-a", strconv.FormatInt(gen, 10), strconv.FormatInt(gen, 10),
			func(k *workercore.ModelKernelArtifact) {
				k.Labels = forgerArtifactLabels(mdf.Name, "decode", gen)
				k.Spec.Source.NodeStore.ForgerRef = workercore.ModelKernelArtifactForgerReference{
					Name: mdf.Name, UID: string(mdf.UID),
				}
			},
		)
	}
	state := func(gen int64) *workercore.ModelDeploymentForgerStateArtifact {
		return newNodeStoreStateArtifact(fmt.Sprintf("qwen-decode-forger-decode-state-gen-%d", gen), mdf, gen)
	}
	refTo := func(sa *workercore.ModelDeploymentForgerStateArtifact) func(*workercore.ModelDeploymentForger) {
		return func(f *workercore.ModelDeploymentForger) {
			f.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
				Name: "decode",
				ForgeStateRef: &workercore.ModelDeploymentForgerStateRef{
					Name: sa.Name, Digest: sa.Spec.Source.NodeStore.ManifestDigest, Generation: sa.Spec.Generation,
				},
			}}
		}
	}
	remaining := func(t *testing.T, cli ctrlcli.Client) (kernels, states []string) {
		t.Helper()
		kl := new(workercore.ModelKernelArtifactList)
		require.NoError(t, cli.List(context.Background(), kl, ctrlcli.InNamespace("team-a")))
		for i := range kl.Items {
			kernels = append(kernels, kl.Items[i].Name)
		}
		sl := new(workercore.ModelDeploymentForgerStateArtifactList)
		require.NoError(t, cli.List(context.Background(), sl, ctrlcli.InNamespace("team-a")))
		for i := range sl.Items {
			states = append(states, sl.Items[i].Name)
		}
		slices.Sort(kernels)
		slices.Sort(states)
		return kernels, states
	}

	cases := []struct {
		name        string
		maxRetained int32
		kernels     []int64
		states      []int64
		referenced  int64
		wantKernels []string
		wantStates  []string
	}{
		{
			name:    "a state goes with its generation's kernel artifact unless referenced",
			kernels: []int64{1, 2, 3}, states: []int64{1, 2, 3}, referenced: 3,
			wantKernels: []string{"qwen-decode-forger-decode-gen-2", "qwen-decode-forger-decode-gen-3"},
			wantStates:  []string{"qwen-decode-forger-decode-state-gen-2", "qwen-decode-forger-decode-state-gen-3"},
		},
		{
			name:    "a failed-kernel generation keeps its state until newer ones supersede it",
			kernels: []int64{2}, states: []int64{1, 2, 3, 4},
			wantKernels: []string{"qwen-decode-forger-decode-gen-2"},
			wantStates: []string{
				"qwen-decode-forger-decode-state-gen-2",
				"qwen-decode-forger-decode-state-gen-3",
				"qwen-decode-forger-decode-state-gen-4",
			},
		},
		{
			name:    "a state inside the retention window still goes when its generation's kernel is pruned",
			kernels: []int64{1, 2, 3}, states: []int64{1, 2},
			wantKernels: []string{"qwen-decode-forger-decode-gen-2", "qwen-decode-forger-decode-gen-3"},
			wantStates:  []string{"qwen-decode-forger-decode-state-gen-2"},
		},
		{
			name:    "state-only generations never evict states paired with surviving kernel artifacts",
			kernels: []int64{1, 2, 3}, states: []int64{1, 2, 3, 4, 5},
			wantKernels: []string{"qwen-decode-forger-decode-gen-2", "qwen-decode-forger-decode-gen-3"},
			wantStates: []string{
				"qwen-decode-forger-decode-state-gen-2",
				"qwen-decode-forger-decode-state-gen-3",
				"qwen-decode-forger-decode-state-gen-4",
				"qwen-decode-forger-decode-state-gen-5",
			},
		},
		{
			name:        "mixed kernel+state and failed state-only generations retain paired states and newest maxRetained state-only",
			maxRetained: 3,
			kernels:     []int64{1, 2, 5},
			states:      []int64{1, 2, 3, 4, 5},
			referenced:  5,
			wantKernels: []string{
				"qwen-decode-forger-decode-gen-1",
				"qwen-decode-forger-decode-gen-2",
				"qwen-decode-forger-decode-gen-5",
			},
			wantStates: []string{
				"qwen-decode-forger-decode-state-gen-1",
				"qwen-decode-forger-decode-state-gen-2",
				"qwen-decode-forger-decode-state-gen-3",
				"qwen-decode-forger-decode-state-gen-4",
				"qwen-decode-forger-decode-state-gen-5",
			},
		},
		{
			name:        "mixed generations prune oldest state-only while preserving older kernel-paired states",
			maxRetained: 3,
			kernels:     []int64{1, 2, 5},
			states:      []int64{1, 2, 3, 4, 5, 6, 7},
			referenced:  7,
			wantKernels: []string{
				"qwen-decode-forger-decode-gen-1",
				"qwen-decode-forger-decode-gen-2",
				"qwen-decode-forger-decode-gen-5",
			},
			wantStates: []string{
				"qwen-decode-forger-decode-state-gen-1",
				"qwen-decode-forger-decode-state-gen-2",
				"qwen-decode-forger-decode-state-gen-4",
				"qwen-decode-forger-decode-state-gen-5",
				"qwen-decode-forger-decode-state-gen-6",
				"qwen-decode-forger-decode-state-gen-7",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := mdf.DeepCopy()
			if tc.maxRetained > 0 {
				f.Spec.Rollout.MaxRetainedGenerations = tc.maxRetained
			}
			var objs []ctrlcli.Object
			var referenced *workercore.ModelDeploymentForgerStateArtifact
			for _, g := range tc.kernels {
				objs = append(objs, kernel(g))
			}
			for _, g := range tc.states {
				sa := state(g)
				objs = append(objs, sa)
				if g == tc.referenced {
					referenced = sa
				}
			}
			if referenced != nil {
				refTo(referenced)(f)
			}
			otherRole := newNodeStoreStateArtifact("qwen-decode-forger-prefill-state-gen-1", f, 1)
			otherForger := newNodeStoreStateArtifact("qwen-decode-forger-decode-state-gen-99", f, 99)
			otherForger.Spec.ForgerRef.UID = "another-forger-uid"
			cli := newForgerTestFakeClient(append([]ctrlcli.Object{f, md, otherRole, otherForger}, objs...)...)

			r := &ModelDeploymentForgerReconciler{Client: cli, APIReader: cli, Recorder: ctrlrecord.NewFakeRecorder(32)}
			require.NoError(t, r.pruneRetiredKernelArtifacts(context.Background(), f, md, "decode"))

			kernels, states := remaining(t, cli)
			assert.Equal(t, tc.wantKernels, kernels)
			wantStates := append(slices.Clone(tc.wantStates), otherRole.Name, otherForger.Name)
			slices.Sort(wantStates)
			assert.Equal(t, wantStates, states, "another role's or forger's state is never pruned")
		})
	}
}

func TestModelDeploymentForger_StateArtifactCannotBindAsKernelArtifact(t *testing.T) {
	mdf := newTestModelDeploymentForger()
	sa := newNodeStoreStateArtifact("qwen-decode-forger-decode-state-gen-1", mdf, 1)
	md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		d.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: sa.Name}
	})
	cli := newForgerTestFakeClient(md, sa)
	r := &ModelDeploymentReconciler{Client: cli, APIReader: cli}

	kernels, err := r.resolveModelDeploymentKernels(context.Background(), md, nil)
	require.NoError(t, err)
	require.Contains(t, kernels.Roles, "decode")
	role := kernels.Roles["decode"]
	assert.True(t, role.Blocked, "the role is held while it names a state artifact as its kernel artifact")
	assert.Equal(t, workercore.ModelDeploymentReasonKernelArtifactNotFound, role.Reason)
	assert.Nil(t, role.Render, "nothing is rendered for a reference that is not a ModelKernelArtifact")

	// The reference resolves against the typed resource, so a kernel artifact of the same name
	// would bind; the state artifact never does.
	assert.True(t, kerrors.IsNotFound(cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(sa), &workercore.ModelKernelArtifact{})))
}

func TestModelDeploymentForger_ForgeStateShadowPipeline(t *testing.T) {
	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	sentinel := newMockSentinelServer(t, key1)
	curNow := time.Date(2026, 11, 27, 20, 0, 0, 0, time.UTC)
	stateDigest := forgerTestStateDigest
	manifestDigest := "sha256:" + strings.Repeat("b", 64)
	dispatchDigest := "sha256:" + strings.Repeat("c", 64)

	node0 := newForgerTestNode("node-0")
	nms0 := &workercore.NodeModelStore{
		ObjectMeta: meta.ObjectMeta{Name: "node-0"},
		Spec:       workercore.NodeModelStoreSpec{PeerSyncEnabled: ptr.To(false)},
	}
	md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		d.Spec.Roles[0].Replicas = 1
	})
	mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
		f.Spec.Mode = workercore.ModelDeploymentForgerModeShadow
		f.Spec.Sandbox.StateOutput = &workercore.ModelDeploymentForgerSandboxStateOutput{Enabled: true}
		f.Spec.Sandbox.RegistryExport = &workercore.ModelDeploymentForgerSandboxRegistryExport{Profile: "team"}
	})
	cli := newForgerTestFakeClient(node0, nms0, md, mdf)
	ctx := context.Background()

	mdRec := &ModelDeploymentReconciler{Client: cli, APIReader: cli}
	_, err := mdRec.Reconcile(ctx, ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(md)})
	require.NoError(t, err)
	var pods core.PodList
	require.NoError(t, cli.List(ctx, &pods, ctrlcli.InNamespace(md.Namespace)))
	require.Len(t, pods.Items, 1)
	markServingPodReadyEligible(t, cli, pods.Items[0].DeepCopy(), "node-0", sentinel.Host, sentinel.Port)

	// The model-manager double answers both kinds and reports the tree ready on the seed node's
	// store before it answers, the way a publish does. Only the campaign state answer echoes the
	// export profile, so the kernel answer records the export as unavailable.
	var mmMu sync.Mutex
	var seenKinds []string
	mmTLS := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var ireq modelstore.IngestTreeRequest
		require.NoError(t, json.NewDecoder(r.Body).Decode(&ireq))
		mmMu.Lock()
		seenKinds = append(seenKinds, ireq.Kind)
		mmMu.Unlock()
		assert.Equal(t, "team", ireq.RegistryExportProfile, "the profile id travels with every ingest")

		digest := manifestDigest
		answer := modelstore.IngestTreeResponse{
			ManifestDigest: digest,
			SizeBytes:      8192,
			FileCount:      4,
			SeedNode:       "node-0",
		}
		if ireq.Kind == modelstore.IngestKindForgeState {
			// The state is ingested while the sandbox is still whole: the verifier is running.
			var sb core.Pod
			require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKey{Namespace: ireq.Namespace, Name: ireq.PodName}, &sb))
			assert.NotNil(t, sb.Status.InitContainerStatuses[1].State.Running, "the sandbox Pod outlives the state ingest")
			digest = stateDigest
			answer.ManifestDigest = digest
			answer.RegistryExportProfile = "team"
		} else {
			answer.DispatchManifestDigest = dispatchDigest
		}
		store := &workercore.NodeModelStore{}
		require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKey{Name: "node-0"}, store))
		store.Status.Models = append(store.Status.Models, workercore.NodeModelStoreModel{
			Digest: digest, State: workercore.NodeModelStoreModelStateReady, SizeBytes: 8192,
			Source: workercore.NodeModelStoreModelSourceForge,
		})
		require.NoError(t, cli.Status().Update(ctx, store))

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(answer)
	}))
	defer mmTLS.Close()
	mmHost, mmPortStr, err := net.SplitHostPort(strings.TrimPrefix(mmTLS.URL, "https://"))
	require.NoError(t, err)
	mmPort, err := strconv.Atoi(mmPortStr)
	require.NoError(t, err)
	tokenFile := filepath.Join(t.TempDir(), "ingest-token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("projected-ingest-jwt"), 0o600))
	ingestCli, err := modelforger.NewIngestClient(
		modelforger.WithIngestTokenFile(tokenFile),
		modelforger.WithIngestInsecureSkipVerify(true),
	)
	require.NoError(t, err)

	now := func() time.Time { return curNow }
	recorder := ctrlrecord.NewFakeRecorder(64)
	r := &ModelDeploymentForgerReconciler{
		Client:        cli,
		APIReader:     cli,
		Recorder:      recorder,
		Now:           now,
		IngestClient:  ingestCli,
		OperatorImage: "gpustack/gpustack-operator:test",
		ResolveSeedEndpoint: func(context.Context, string) (string, int, error) {
			return mmHost, mmPort, nil
		},
	}
	mkaRec := &ModelKernelArtifactReconciler{Client: cli, Recorder: ctrlrecord.NewFakeRecorder(32), Now: now}
	saRec := &ModelDeploymentForgerStateArtifactReconciler{Client: cli, Recorder: ctrlrecord.NewFakeRecorder(32), Now: now}
	pfRec := &ModelPrefetchReconciler{Client: cli, Recorder: ctrlrecord.NewFakeRecorder(32), Now: now}
	req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}

	// Finalizer -> Probing -> Forging.
	for i := 0; i < 3; i++ {
		_, err = r.Reconcile(ctx, req)
		require.NoError(t, err)
	}
	var mid workercore.ModelDeploymentForger
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &mid))
	rs := findForgerRoleStatus(&mid, "decode")
	require.NotNil(t, rs)
	require.NotNil(t, rs.ActiveSandbox)
	assert.Nil(t, rs.ForgeStateRef, "a first generation is a cold start")
	sbPodKey := ctrlcli.ObjectKey{Namespace: md.Namespace, Name: rs.ActiveSandbox.PodName}
	sbCMKey := ctrlcli.ObjectKey{Namespace: md.Namespace, Name: rs.ActiveSandbox.ConfigMapName}

	// The runner terminates while the verifier keeps running: the state is ingested now.
	var sbPod core.Pod
	require.NoError(t, cli.Get(ctx, sbPodKey, &sbPod))
	sbPod.Spec.NodeName = "node-0"
	require.NoError(t, cli.Update(ctx, &sbPod))
	require.NoError(t, cli.Get(ctx, sbPodKey, &sbPod))
	sbPod.Status.Phase = core.PodPending
	sbPod.Status.InitContainerStatuses = []core.ContainerStatus{
		{Name: modelforger.RunnerContainerName, State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 0}}},
		{Name: modelforger.VerifierContainerName, State: core.ContainerState{Running: &core.ContainerStateRunning{}}},
	}
	require.NoError(t, cli.Status().Update(ctx, &sbPod))

	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &mid))
	rs = findForgerRoleStatus(&mid, "decode")
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseVerifying, rs.Phase)
	require.NotNil(t, rs.ForgeStateRef)
	assert.Equal(t, "qwen-decode-forger-decode-state-gen-1", rs.ForgeStateRef.Name)
	assert.Equal(t, stateDigest, rs.ForgeStateRef.Digest)
	assert.Equal(t, int64(1), rs.ForgeStateRef.Generation)
	assert.Empty(t, rs.Generations, "a generation in flight has no terminal record")
	assert.Equal(t, []string{modelstore.IngestKindForgeState}, seenKinds)
	require.NoError(t, cli.Get(ctx, sbPodKey, &sbPod), "the sandbox Pod outlives the state ingest")

	artifacts := listStateArtifacts(t, cli, md.Namespace)
	require.Len(t, artifacts, 1)
	sa := artifacts[0]
	assert.Equal(t, "sha256:"+strings.Repeat("e", 64), sa.Spec.Source.NodeStore.ManifestDigest)
	assert.Equal(t, "node-0", sa.Spec.Source.NodeStore.SeedNode)
	assert.Equal(t, workercore.ModelDeploymentForgerStateArtifactForgerReference{Name: mdf.Name, UID: string(mdf.UID)}, sa.Spec.ForgerRef)
	assert.Equal(t, "decode", sa.Spec.Role)
	assert.Equal(t, int64(1), sa.Spec.Generation)
	assert.Equal(t, workercore.ModelDeploymentForgerStateArtifactCompatibility{
		Engine: "vLLM", EngineVersion: "0.19", Manufacturer: nodefeature.ManufacturerNVIDIA, Architecture: "sm_90a",
	}, sa.Spec.Compatibility, "compatibility is copied from the forge request with the version normalized as admission requires")
	assert.Equal(t, forgerArtifactLabels(mdf.Name, "decode", 1), sa.Labels)
	require.Len(t, sa.OwnerReferences, 1)
	assert.Equal(t, "ModelDeploymentForger", sa.OwnerReferences[0].Kind)
	assert.Equal(t, mdf.Name, sa.OwnerReferences[0].Name)
	require.NotNil(t, sa.OwnerReferences[0].Controller)
	assert.True(t, *sa.OwnerReferences[0].Controller, "the artifact is deleted with its forger")

	// The verifier terminates: the kernel is ingested and the sandbox is released.
	require.NoError(t, cli.Get(ctx, sbPodKey, &sbPod))
	sbPod.Status.Phase = core.PodRunning
	sbPod.Status.InitContainerStatuses[1].State = core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 0}}
	require.NoError(t, cli.Status().Update(ctx, &sbPod))
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, []string{modelstore.IngestKindForgeState, modelstore.IngestKindKernel}, seenKinds)
	var createdMKA workercore.ModelKernelArtifact
	assert.NoError(t, cli.Get(ctx, ctrlcli.ObjectKey{Namespace: md.Namespace, Name: "qwen-decode-forger-decode-gen-1"}, &createdMKA))
	assert.True(t, kerrors.IsNotFound(cli.Get(ctx, sbPodKey, &core.Pod{})))
	assert.True(t, kerrors.IsNotFound(cli.Get(ctx, sbCMKey, &core.ConfigMap{})))

	// Pins, then both artifacts resolve; the referenced state is pinned on its seed node.
	_, err = pfRec.Reconcile(ctx, ctrlreconcile.Request{NamespacedName: ctrlcli.ObjectKey{Name: nodeModelStorePinnedRequestName}})
	require.NoError(t, err)
	_, err = mkaRec.Reconcile(ctx, ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(&createdMKA)})
	require.NoError(t, err)
	saKey := ctrlcli.ObjectKeyFromObject(&sa)
	_, err = saRec.Reconcile(ctx, ctrl.Request{NamespacedName: saKey})
	require.NoError(t, err)
	require.NoError(t, cli.Get(ctx, saKey, &sa))
	assert.True(t, ModelDeploymentForgerStateArtifactConditionResolved.IsTrue(&sa))
	require.NotNil(t, sa.Status.Nodes)
	assert.Equal(t, int32(1), sa.Status.Nodes.Ready)
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKey{Name: "node-0"}, nms0))
	assert.ElementsMatch(t, []string{stateDigest, manifestDigest}, nms0.Spec.Pinned)
	_, err = saRec.Reconcile(ctx, ctrl.Request{NamespacedName: saKey})
	require.NoError(t, err)
	require.NoError(t, cli.Get(ctx, saKey, &sa))
	assert.True(t, ModelDeploymentForgerStateArtifactConditionPinned.IsTrue(&sa), "the referenced state is pinned on its seed node")

	// The generation completes with its clauses, whatever the export did.
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &mid))
	rs = findForgerRoleStatus(&mid, "decode")
	require.Len(t, rs.Generations, 1)
	gen := rs.Generations[0]
	assert.Equal(t, workercore.ModelDeploymentForgerGenerationOutcomePromoted, gen.Outcome)
	assert.Equal(t, "ShadowPublished", gen.Reason)
	assert.Equal(t,
		"[previousState=ColdStart] [forgeState=ForgeStatePublished artifact=qwen-decode-forger-decode-state-gen-1] "+
			"[registryExport=RegistryExportUnavailable profile=team] "+
			"verified kernel artifact published in Shadow mode without mutating target deployment",
		gen.Message)
	events := strings.Join(drainFakeEvents(recorder), "\n")
	assert.NotContains(t, events, "ColdStart", "a cold start is a valid state and raises no Event")
	assert.Contains(t, events, "ForgeStatePublished")
	assert.Contains(t, events, "RegistryExportUnavailable")
	assert.NotContains(t, events, "ForgeStateUnavailable")

	// The next generation launches with a new bottleneck and mounts the previous state read-only.
	curNow = curNow.Add(700 * time.Second)
	key2 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 8192)
	sentinel.SetProbeSingleKey(key2, modelkernelkey.OpFamilyRMSNorm, "rmsnorm_h8192")
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &mid))
	rs = findForgerRoleStatus(&mid, "decode")
	require.NotNil(t, rs)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseForging, rs.Phase, "a new bottleneck launches a new sandbox")
	require.NotNil(t, rs.ActiveSandbox)
	var sb2 core.Pod
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKey{Namespace: md.Namespace, Name: rs.ActiveSandbox.PodName}, &sb2))
	var previous *core.Volume
	for i := range sb2.Spec.Volumes {
		if sb2.Spec.Volumes[i].Name == forgerPreviousStateVolumeName {
			previous = &sb2.Spec.Volumes[i]
		}
	}
	require.NotNil(t, previous, "the next sandbox mounts the previous campaign state")
	require.NotNil(t, previous.CSI)
	assert.Equal(t, map[string]string{
		modelstore.VolumeAttrArtifactKind:   modelstore.ArtifactKindForgeState,
		modelstore.VolumeAttrArtifact:       sa.Name,
		modelstore.VolumeAttrArtifactUID:    string(sa.UID),
		modelstore.VolumeAttrManifestDigest: stateDigest,
	}, previous.CSI.VolumeAttributes)
	var runner core.Container
	for _, c := range sb2.Spec.InitContainers {
		if c.Name == modelforger.RunnerContainerName {
			runner = c
		}
	}
	assert.Contains(t, runner.VolumeMounts, core.VolumeMount{
		Name: forgerPreviousStateVolumeName, MountPath: forgerPreviousStateMountPath, ReadOnly: true,
	})
	volumes := make([]string, 0, len(sb2.Spec.Volumes))
	for _, v := range sb2.Spec.Volumes {
		volumes = append(volumes, v.Name)
	}
	assert.Contains(t, volumes, modelforger.StateVolumeName, "the writable state output stays beside the read-only previous state")
	assert.Equal(t, []string{modelstore.IngestKindForgeState, modelstore.IngestKindKernel}, seenKinds, "a launch ingests nothing")
}

func TestModelDeploymentForger_ForgeStateAdoptsArtifactAfterFailedStatusWrite(t *testing.T) {
	now := time.Date(2026, 11, 27, 14, 0, 0, 0, time.UTC)
	fx := newForgeStateSandbox(t, nil)
	baseCli := newForgerTestFakeClient(fx.md, fx.mdf, fx.cm, fx.pod)
	var statusWriteFailed atomic.Bool
	cli := interceptor.NewClient(baseCli.(ctrlcli.WithWatch), interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c ctrlcli.Client, sub string, obj ctrlcli.Object, opts ...ctrlcli.SubResourceUpdateOption) error {
			if f, ok := obj.(*workercore.ModelDeploymentForger); ok && !statusWriteFailed.Load() {
				if rs := findForgerRoleStatus(f, "decode"); rs != nil && rs.ForgeStateRef != nil {
					statusWriteFailed.Store(true)
					return errors.New("injected status write failure")
				}
			}
			return c.SubResource(sub).Update(ctx, obj, opts...)
		},
	})
	ing := &recordingIngestClient{}
	ing.answer(modelstore.IngestKindForgeState, forgeStateAnswer(forgerTestStateDigest, ""), nil)
	r := newForgeStateReconciler(cli, ing, now)
	req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(fx.mdf)}
	ctx := context.Background()

	// Pass 1: the artifact is created, the status write fails, and the sandbox is kept.
	_, err := r.Reconcile(ctx, req)
	require.Error(t, err)
	assert.True(t, statusWriteFailed.Load(), "the failure was injected on the write that carries the reference")
	require.Len(t, listStateArtifacts(t, cli, "team-a"), 1)
	var got workercore.ModelDeploymentForger
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &got))
	rs := findForgerRoleStatus(&got, "decode")
	require.NotNil(t, rs)
	assert.Nil(t, rs.ForgeStateRef, "the failed write left no reference on disk")
	require.NotNil(t, rs.ActiveSandbox, "an open ingest keeps the sandbox")
	assert.NotContains(t, strings.Join(drainFakeEvents(r.Recorder), "\n"), "ForgeStatePublished",
		"a reference that is not on disk is not announced")

	// Pass 2: even if the sandbox directory was torn down in the meantime, publishForgeState
	// checks for the existing deterministic artifact first and adopts it without calling IngestTree again.
	ing.answer(modelstore.IngestKindForgeState, nil, &modelforger.IngestError{
		StatusCode: http.StatusUnprocessableEntity,
		Reason:     "InvalidSandboxOutput",
		Err:        modelforger.ErrIngestInvalidOutput,
	})
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Len(t, ing.callsOf(modelstore.IngestKindForgeState), 1, "crash-recovery adopts the existing artifact without a second IngestTree call")
	artifacts := listStateArtifacts(t, cli, "team-a")
	require.Len(t, artifacts, 1, "the artifact the first pass created is adopted, not duplicated")
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &got))
	rs = findForgerRoleStatus(&got, "decode")
	require.NotNil(t, rs.ForgeStateRef, "the reference reaches the disk on the second pass")
	assert.Equal(t, artifacts[0].Name, rs.ForgeStateRef.Name)
	assert.Equal(t, forgerTestStateDigest, rs.ForgeStateRef.Digest)
	assert.Nil(t, rs.ActiveSandbox)
	require.Len(t, rs.Generations, 1)
	assert.Equal(t, "VerificationFailed", rs.Generations[0].Reason)
	assert.Equal(t, 1, strings.Count(rs.Generations[0].Message, "[forgeState=ForgeStatePublished "),
		"generation message %q", rs.Generations[0].Message)
	assert.Equal(t, 1, strings.Count(strings.Join(drainFakeEvents(r.Recorder), "\n"), "ForgeStatePublished"))
}

func TestModelDeploymentForger_ForgeStateArtifactAdoptionAndConflict(t *testing.T) {
	now := time.Date(2026, 11, 27, 14, 0, 0, 0, time.UTC)

	cases := []struct {
		name            string
		forgerUID       string
		digest          string
		raceAfterIngest bool
		wantIngestCalls int
		wantRef         bool
		wantSkipped     string
	}{
		{
			name:            "an existing artifact of the same forger, role, and generation is adopted before ingest",
			digest:          forgerTestStateDigest,
			wantIngestCalls: 0,
			wantRef:         true,
		},
		{
			name:            "an existing artifact owned by another forger UID is rejected before ingest",
			forgerUID:       "another-forger-uid",
			digest:          "sha256:" + strings.Repeat("9", 64),
			wantIngestCalls: 0,
			wantSkipped:     "ArtifactNameConflict",
		},
		{
			name:            "a racing AlreadyExists with another digest during Create is rejected",
			digest:          "sha256:" + strings.Repeat("9", 64),
			raceAfterIngest: true,
			wantIngestCalls: 1,
			wantSkipped:     "ArtifactNameConflict",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fx := newForgeStateSandbox(t, nil)
			existing := newNodeStoreStateArtifact("qwen-decode-forger-decode-state-gen-1", fx.mdf, 1)
			existing.UID = "preexisting-uid"
			existing.Spec.Source.NodeStore.ManifestDigest = tc.digest
			if tc.forgerUID != "" {
				existing.Spec.ForgerRef.UID = tc.forgerUID
			}
			objs := []ctrlcli.Object{fx.md, fx.mdf, fx.cm, fx.pod}
			if !tc.raceAfterIngest {
				objs = append(objs, existing)
			}
			cli := newForgerTestFakeClient(objs...)
			ing := &recordingIngestClient{}
			if tc.raceAfterIngest {
				ing.answers = map[string]func(modelstore.IngestTreeRequest) (*modelstore.IngestTreeResponse, error){
					modelstore.IngestKindForgeState: func(modelstore.IngestTreeRequest) (*modelstore.IngestTreeResponse, error) {
						require.NoError(t, cli.Create(context.Background(), existing.DeepCopy()))
						return forgeStateAnswer(forgerTestStateDigest, ""), nil
					},
				}
			} else {
				ing.answer(modelstore.IngestKindForgeState, forgeStateAnswer(forgerTestStateDigest, ""), nil)
			}
			r := newForgeStateReconciler(cli, ing, now)
			req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(fx.mdf)}
			ctx := context.Background()

			_, err := r.Reconcile(ctx, req)
			require.NoError(t, err)

			assert.Len(t, ing.callsOf(modelstore.IngestKindForgeState), tc.wantIngestCalls)
			artifacts := listStateArtifacts(t, cli, "team-a")
			require.Len(t, artifacts, 1, "an existing name is never recreated")
			assert.Equal(t, types.UID("preexisting-uid"), artifacts[0].UID)
			var got workercore.ModelDeploymentForger
			require.NoError(t, cli.Get(ctx, req.NamespacedName, &got))
			rs := findForgerRoleStatus(&got, "decode")
			require.NotNil(t, rs)
			assert.Nil(t, rs.ActiveSandbox)
			require.Len(t, rs.Generations, 1)
			assert.Equal(t, "VerificationFailed", rs.Generations[0].Reason, "the kernel verdict is untouched")
			switch {
			case tc.wantRef:
				require.NotNil(t, rs.ForgeStateRef)
				assert.Equal(t, existing.Name, rs.ForgeStateRef.Name)
				assert.Equal(t, tc.digest, rs.ForgeStateRef.Digest)
				assert.True(t, strings.HasPrefix(rs.Generations[0].Message,
					"[forgeState=ForgeStatePublished artifact="+existing.Name+"] forge-verifier exited with code 2"),
					"generation message %q", rs.Generations[0].Message)
			case tc.wantSkipped != "":
				assert.Nil(t, rs.ForgeStateRef)
				assert.True(t, strings.HasPrefix(rs.Generations[0].Message,
					"[forgeState=ForgeStateSkipped reason="+tc.wantSkipped+"] forge-verifier exited with code 2"),
					"generation message %q", rs.Generations[0].Message)
				var untouched workercore.ModelDeploymentForgerStateArtifact
				require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(existing), &untouched))
				assert.Equal(t, tc.digest, untouched.Spec.Source.NodeStore.ManifestDigest, "the conflicting artifact is left alone")
				assert.Empty(t, untouched.Status.Conditions)
			}
		})
	}
}

func TestModelDeploymentForger_ForgeStateConfigMapRead(t *testing.T) {
	now := time.Date(2026, 11, 27, 14, 0, 0, 0, time.UTC)

	t.Run("a transient ConfigMap read keeps the ingest open and records nothing yet", func(t *testing.T) {
		fx := newForgeStateSandbox(t, nil)
		baseCli := newForgerTestFakeClient(fx.md, fx.mdf, fx.cm, fx.pod)
		var failOnce atomic.Bool
		failOnce.Store(true)
		cli := interceptor.NewClient(baseCli.(ctrlcli.WithWatch), interceptor.Funcs{
			Get: func(ctx context.Context, c ctrlcli.WithWatch, key ctrlcli.ObjectKey, obj ctrlcli.Object, opts ...ctrlcli.GetOption) error {
				if _, ok := obj.(*core.ConfigMap); ok && failOnce.Load() {
					failOnce.Store(false)
					return &kerrors.StatusError{ErrStatus: meta.Status{Code: http.StatusServiceUnavailable, Message: "api server busy"}}
				}
				return c.Get(ctx, key, obj, opts...)
			},
		})
		ing := &recordingIngestClient{}
		ing.answer(modelstore.IngestKindForgeState, forgeStateAnswer(forgerTestStateDigest, ""), nil)
		r := newForgeStateReconciler(cli, ing, now)
		req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(fx.mdf)}
		ctx := context.Background()

		res, err := r.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Equal(t, forgerIdleRetryInterval, res.RequeueAfter)
		assert.Empty(t, ing.callsOf(modelstore.IngestKindForgeState), "nothing is ingested before the request is read")
		assert.Empty(t, listStateArtifacts(t, cli, "team-a"))
		var got workercore.ModelDeploymentForger
		require.NoError(t, cli.Get(ctx, req.NamespacedName, &got))
		rs := findForgerRoleStatus(&got, "decode")
		require.NotNil(t, rs)
		assert.Empty(t, rs.Generations)
		assert.Nil(t, rs.ForgeStateRef)
		require.NotNil(t, rs.ActiveSandbox, "the sandbox is kept while the read stays open")
		assert.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(fx.pod), &core.Pod{}))
		assert.Empty(t, drainFakeEvents(r.Recorder))

		// The next pass reads the ConfigMap and publishes.
		_, err = r.Reconcile(ctx, req)
		require.NoError(t, err)
		assert.Len(t, ing.callsOf(modelstore.IngestKindForgeState), 1)
		require.NoError(t, cli.Get(ctx, req.NamespacedName, &got))
		rs = findForgerRoleStatus(&got, "decode")
		require.NotNil(t, rs.ForgeStateRef)
		assert.Equal(t, forgerIdleRetryInterval, res.RequeueAfter)
	})

	for _, tc := range []struct {
		name   string
		mutate func(*forgeStateSandbox)
	}{
		{
			name:   "a missing ConfigMap is final",
			mutate: func(fx *forgeStateSandbox) { fx.cm = nil },
		},
		{
			name: "a ConfigMap without a forge request is final",
			mutate: func(fx *forgeStateSandbox) {
				fx.cm.Data = map[string]string{"forge-request.json": "{\"schemaVersion\":\"gpustack-forge-dispatch/v1\"}"}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fx := newForgeStateSandbox(t, tc.mutate)
			objs := []ctrlcli.Object{fx.md, fx.mdf, fx.pod}
			if fx.cm != nil {
				objs = append(objs, fx.cm)
			}
			cli := newForgerTestFakeClient(objs...)
			ing := &recordingIngestClient{}
			ing.answer(modelstore.IngestKindForgeState, forgeStateAnswer(forgerTestStateDigest, ""), nil)
			r := newForgeStateReconciler(cli, ing, now)
			req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(fx.mdf)}
			ctx := context.Background()

			_, err := r.Reconcile(ctx, req)
			require.NoError(t, err)

			assert.Empty(t, ing.callsOf(modelstore.IngestKindForgeState), "an unreadable request ingests nothing")
			assert.Empty(t, listStateArtifacts(t, cli, "team-a"))
			var got workercore.ModelDeploymentForger
			require.NoError(t, cli.Get(ctx, req.NamespacedName, &got))
			rs := findForgerRoleStatus(&got, "decode")
			require.NotNil(t, rs)
			assert.Nil(t, rs.ActiveSandbox)
			assert.Nil(t, rs.ForgeStateRef)
			require.Len(t, rs.Generations, 1)
			assert.Equal(t, "VerificationFailed", rs.Generations[0].Reason)
			assert.True(t, strings.HasPrefix(rs.Generations[0].Message,
				"[forgeState=ForgeStateSkipped reason=InvalidSandboxInput] forge-verifier exited with code 2"),
				"generation message %q", rs.Generations[0].Message)
			assert.Contains(t, strings.Join(drainFakeEvents(r.Recorder), "\n"), "had no readable",
				"the Event carries the detail; the clause carries the reason")
			assert.True(t, kerrors.IsNotFound(cli.Get(ctx, ctrlcli.ObjectKeyFromObject(fx.pod), &core.Pod{})))
		})
	}
}

func TestModelDeploymentForger_ForgeStateIngestGrace(t *testing.T) {
	now := time.Date(2026, 11, 27, 14, 0, 0, 0, time.UTC)
	started := meta.NewTime(now.Add(-30 * time.Second))
	fx := newForgeStateSandbox(t, func(fx *forgeStateSandbox) {
		fx.setVerifierRunning()
		fx.mdf.Spec.Sandbox.ActiveDeadlineSeconds = 60
		fx.mdf.Status.Roles[0].ActiveSandbox.StartedAt = &started
	})
	cli := newForgerTestFakeClient(fx.md, fx.mdf, fx.cm, fx.pod)
	ing := &recordingIngestClient{}
	ing.answer(modelstore.IngestKindForgeState, nil, &modelforger.IngestError{
		StatusCode: http.StatusServiceUnavailable,
		Reason:     "NotReady",
		Err:        modelforger.ErrIngestServerError,
	})
	r := newForgeStateReconciler(cli, ing, now)
	req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(fx.mdf)}
	ctx := context.Background()

	// Inside deadline plus grace the answer is waited for, with the sandbox untouched.
	res, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, forgerIdleRetryInterval, res.RequeueAfter)
	assert.Len(t, ing.callsOf(modelstore.IngestKindForgeState), 1)
	var got workercore.ModelDeploymentForger
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &got))
	rs := findForgerRoleStatus(&got, "decode")
	require.NotNil(t, rs)
	require.NotNil(t, rs.ActiveSandbox)
	assert.Empty(t, rs.Generations)
	assert.Empty(t, drainFakeEvents(r.Recorder))
	assert.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(fx.pod), &core.Pod{}))

	// Past it the state is given up, recorded, and the sandbox released.
	pastGrace := started.Add(60*time.Second + forgerStateIngestGrace + time.Second)
	r.Now = func() time.Time { return pastGrace }
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Len(t, ing.callsOf(modelstore.IngestKindForgeState), 2)
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &got))
	rs = findForgerRoleStatus(&got, "decode")
	require.NotNil(t, rs)
	assert.Nil(t, rs.ActiveSandbox)
	assert.Nil(t, rs.ForgeStateRef)
	require.Len(t, rs.Generations, 1)
	assert.Equal(t, "SandboxTimeout", rs.Generations[0].Reason)
	assert.True(t, strings.HasPrefix(rs.Generations[0].Message,
		"[forgeState=ForgeStateSkipped reason=IngestTimeout last=NotReady] "),
		"generation message %q", rs.Generations[0].Message)
	assert.True(t, kerrors.IsNotFound(cli.Get(ctx, ctrlcli.ObjectKeyFromObject(fx.pod), &core.Pod{})))
	assert.Contains(t, strings.Join(drainFakeEvents(r.Recorder), "\n"), "ForgeStateSkipped")
}

func TestModelDeploymentForger_ForgeStateIngestRefusalsNotWaitedOut(t *testing.T) {
	now := time.Date(2026, 11, 27, 14, 0, 0, 0, time.UTC)
	cases := []struct {
		name       string
		err        error
		wantReason string
	}{
		{
			name: "an unauthorized ingest is permanent",
			err: &modelforger.IngestError{
				StatusCode: http.StatusUnauthorized,
				Reason:     "Unauthorized",
				Err:        modelforger.ErrIngestUnauthorized,
			},
			wantReason: "IngestUnauthorized",
		},
		{
			name:       "a refused redirect is permanent",
			err:        fmt.Errorf("%w: status %d", modelforger.ErrIngestRedirectRefused, http.StatusFound),
			wantReason: "IngestRedirectRefused",
		},
		{
			name: "an ingest out of node storage stays retryable within the grace",
			err: &modelforger.IngestError{
				StatusCode: http.StatusInsufficientStorage,
				Reason:     "ReserveFailed",
				Err:        modelforger.ErrIngestInsufficientStorage,
			},
			wantReason: "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// The verifier already failed: whatever the ingest does, the flow reaches its terminal
			// record in the same pass, so a permanent refusal lands on the generation at once.
			fx := newForgeStateSandbox(t, nil)
			cli := newForgerTestFakeClient(fx.md, fx.mdf, fx.cm, fx.pod)
			ing := &recordingIngestClient{}
			ing.answer(modelstore.IngestKindForgeState, nil, tc.err)
			r := newForgeStateReconciler(cli, ing, now)
			req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(fx.mdf)}
			ctx := context.Background()

			_, err := r.Reconcile(ctx, req)
			require.NoError(t, err)
			var got workercore.ModelDeploymentForger
			require.NoError(t, cli.Get(ctx, req.NamespacedName, &got))
			rs := findForgerRoleStatus(&got, "decode")
			require.NotNil(t, rs)
			require.Len(t, ing.callsOf(modelstore.IngestKindForgeState), 1, "the refusal was offered once")

			if tc.wantReason == "" {
				// Storage is waited out like an outage: the sandbox is kept and the answer retried.
				require.NotNil(t, rs.ActiveSandbox)
				assert.Empty(t, rs.Generations)
				assert.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(fx.pod), &core.Pod{}))
				assert.Empty(t, drainFakeEvents(r.Recorder))
				return
			}
			assert.Nil(t, rs.ActiveSandbox)
			require.Len(t, rs.Generations, 1)
			assert.Equal(t, "VerificationFailed", rs.Generations[0].Reason)
			assert.True(t, strings.HasPrefix(rs.Generations[0].Message,
				"[forgeState=ForgeStateSkipped reason="+tc.wantReason+"] "),
				"generation message %q", rs.Generations[0].Message)
			assert.True(t, kerrors.IsNotFound(cli.Get(ctx, ctrlcli.ObjectKeyFromObject(fx.pod), &core.Pod{})))
			assert.Contains(t, strings.Join(drainFakeEvents(r.Recorder), "\n"), "campaign state not published",
				"the skip Event carries the refusal")
		})
	}
}

func TestModelDeploymentForger_ForgeStateIngestTimeoutNamesTheLastError(t *testing.T) {
	now := time.Date(2026, 11, 27, 14, 0, 0, 0, time.UTC)
	started := meta.NewTime(now.Add(-30 * time.Second))
	fx := newForgeStateSandbox(t, func(fx *forgeStateSandbox) {
		fx.setVerifierRunning()
		fx.mdf.Spec.Sandbox.ActiveDeadlineSeconds = 60
		fx.mdf.Status.Roles[0].ActiveSandbox.StartedAt = &started
	})
	cli := newForgerTestFakeClient(fx.md, fx.mdf, fx.cm, fx.pod)
	ing := &recordingIngestClient{}
	ing.answer(modelstore.IngestKindForgeState, nil, &modelforger.IngestError{
		StatusCode: http.StatusInsufficientStorage,
		Reason:     "ReserveFailed",
		Err:        modelforger.ErrIngestInsufficientStorage,
	})
	r := newForgeStateReconciler(cli, ing, now)
	req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(fx.mdf)}
	ctx := context.Background()

	// Inside the grace the answer is waited for, whatever it was.
	res, err := r.Reconcile(ctx, req)
	require.NoError(t, err)
	assert.Equal(t, forgerIdleRetryInterval, res.RequeueAfter)
	assert.Len(t, ing.callsOf(modelstore.IngestKindForgeState), 1)

	// Past it the skip names the failure that was being waited out, not only the timeout.
	pastGrace := started.Add(60*time.Second + forgerStateIngestGrace + time.Second)
	r.Now = func() time.Time { return pastGrace }
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	var got workercore.ModelDeploymentForger
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &got))
	rs := findForgerRoleStatus(&got, "decode")
	require.NotNil(t, rs)
	assert.Nil(t, rs.ActiveSandbox)
	require.Len(t, rs.Generations, 1)
	assert.Equal(t, "SandboxTimeout", rs.Generations[0].Reason)
	assert.True(t, strings.HasPrefix(rs.Generations[0].Message,
		"[forgeState=ForgeStateSkipped reason=IngestTimeout last=ReserveFailed] "),
		"generation message %q", rs.Generations[0].Message)
	assert.True(t, kerrors.IsNotFound(cli.Get(ctx, ctrlcli.ObjectKeyFromObject(fx.pod), &core.Pod{})))
}

func TestModelDeploymentForger_RecordsTheExportRefusalReason(t *testing.T) {
	now := time.Date(2026, 11, 27, 14, 0, 0, 0, time.UTC)
	mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
		f.Spec.Sandbox.StateOutput = &workercore.ModelDeploymentForgerSandboxStateOutput{Enabled: true}
		f.Spec.Sandbox.RegistryExport = &workercore.ModelDeploymentForgerSandboxRegistryExport{Profile: "team"}
	})
	rs := &workercore.ModelDeploymentForgerRoleStatus{Name: "decode", ActiveGeneration: 3}

	// A ledger that refused the export names its reason; the clause and the Event carry it.
	r := newForgeStateReconciler(newForgerTestFakeClient(mdf), &recordingIngestClient{}, now)
	r.recordIngestExportClause(mdf, rs, "", registryexport.ReasonRegistryExportQueueFull)
	assert.Equal(t, "[registryExport=RegistryExportQueueFull profile=team] done",
		r.generationMessage(mdf, "decode", 3, "done"))
	events := strings.Join(drainFakeEvents(r.Recorder), "\n")
	assert.Contains(t, events, "RegistryExportQueueFull")
	assert.Contains(t, events, "not queued")

	// An empty echo keeps the profile-missing clause the way it always read.
	r = newForgeStateReconciler(newForgerTestFakeClient(mdf), &recordingIngestClient{}, now)
	r.recordIngestExportClause(mdf, rs, "", "")
	assert.Equal(t, "[registryExport=RegistryExportUnavailable profile=team] done",
		r.generationMessage(mdf, "decode", 3, "done"))
	assert.Contains(t, strings.Join(drainFakeEvents(r.Recorder), "\n"), "no registryExport profile")

	// A retry that later queues the export clears any stale registryExport refusal clause.
	r = newForgeStateReconciler(newForgerTestFakeClient(mdf), &recordingIngestClient{}, now)
	r.rememberGenerationClause(mdf.UID, "decode", 3, "[forgeState=ForgeStatePublished artifact=sa-3]")
	r.recordIngestExportClause(mdf, rs, "", registryexport.ReasonRegistryExportQueueFull)
	r.recordIngestExportClause(mdf, rs, "team", "")
	assert.Equal(t, "[forgeState=ForgeStatePublished artifact=sa-3] done",
		r.generationMessage(mdf, "decode", 3, "done"))
}

func newTestModelManagerTLSBundle(t *testing.T, dnsName string) (caFile string, serverCert tls.Certificate) {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	now := time.Now().Add(-time.Minute)
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "test-model-manager-ca"},
		NotBefore:             now,
		NotAfter:              now.Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	require.NoError(t, err)
	caParsed, err := x509.ParseCertificate(caDER)
	require.NoError(t, err)

	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	leafTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: dnsName},
		DNSNames:     []string{dnsName},
		NotBefore:    now,
		NotAfter:     now.Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTmpl, caParsed, &leafKey.PublicKey, caKey)
	require.NoError(t, err)
	leafKeyDER, err := x509.MarshalECPrivateKey(leafKey)
	require.NoError(t, err)

	caPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER})
	leafPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: leafDER})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: leafKeyDER})

	caFile = filepath.Join(t.TempDir(), "ca.crt")
	require.NoError(t, os.WriteFile(caFile, caPEM, 0o600))
	cert, err := tls.X509KeyPair(leafPEM, keyPEM)
	require.NoError(t, err)
	return caFile, cert
}

func TestModelDeploymentForger_IngestClientModelManagerTLSVerification(t *testing.T) {
	wantServerName := fmt.Sprintf("%s.%s.svc.cluster.local", system.ModelManagerServiceAccount.Get(), kuberess.SystemNamespaceName)
	caFile, validCert := newTestModelManagerTLSBundle(t, wantServerName)
	_, wrongSANCert := newTestModelManagerTLSBundle(t, "wrong-service.default.svc.cluster.local")

	tokenFile := filepath.Join(t.TempDir(), "token")
	require.NoError(t, os.WriteFile(tokenFile, []byte("ingest-jwt"), 0o600))

	r := &ModelDeploymentForgerReconciler{
		modelManagerCertCAFile: caFile,
		ingestTokenFile:        tokenFile,
	}
	ic, err := r.ingestClient()
	require.NoError(t, err)

	goodSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(modelstore.IngestTreeResponse{
			ManifestDigest: "sha256:" + strings.Repeat("a", 64),
			SeedNode:       "node-0",
		})
	}))
	goodSrv.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{validCert}}
	goodSrv.StartTLS()
	defer goodSrv.Close()

	goodHost, goodPortStr, err := net.SplitHostPort(strings.TrimPrefix(goodSrv.URL, "https://"))
	require.NoError(t, err)
	goodPort, err := strconv.Atoi(goodPortStr)
	require.NoError(t, err)

	resp, err := ic.IngestTree(context.Background(), goodHost, goodPort, modelstore.IngestTreeRequest{
		Namespace:  "team-a",
		ForgerName: "qwen-forger",
		PodName:    "sb-1",
		PodUID:     "uid-1",
		Kind:       modelstore.IngestKindForgeState,
	})
	require.NoError(t, err, "DNS-SAN certificate signed by model-manager CA must verify when dialing Pod IP")
	assert.Equal(t, "sha256:"+strings.Repeat("a", 64), resp.ManifestDigest)

	badSrv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	badSrv.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{wrongSANCert}}
	badSrv.StartTLS()
	defer badSrv.Close()

	badHost, badPortStr, err := net.SplitHostPort(strings.TrimPrefix(badSrv.URL, "https://"))
	require.NoError(t, err)
	badPort, err := strconv.Atoi(badPortStr)
	require.NoError(t, err)

	_, err = ic.IngestTree(context.Background(), badHost, badPort, modelstore.IngestTreeRequest{
		Namespace:  "team-a",
		ForgerName: "qwen-forger",
		PodName:    "sb-1",
		PodUID:     "uid-1",
		Kind:       modelstore.IngestKindForgeState,
	})
	require.Error(t, err, "untrusted or mismatched SAN certificate must fail TLS verification")
}

func TestModelDeploymentForger_StepWrappedSandboxOutcomesAndStartTimeTimeout(t *testing.T) {
	now := time.Date(2026, 11, 27, 14, 0, 0, 0, time.UTC)

	cases := []struct {
		name             string
		runnerStepMsg    string
		verifierStepMsg  string
		wantOutcome      workercore.ModelDeploymentForgerGenerationOutcome
		wantReason       string
		wantMisconf      bool
		wantDiagContains string
	}{
		{
			name:             "step-wrapped runner exit 1 publishes state while forge-hold runs, then skips and deletes Pod",
			runnerStepMsg:    modelforger.FormatStepTermination(1, "search trace header\nexhausted budget without speedup"),
			verifierStepMsg:  modelforger.FormatStepSkipped(),
			wantOutcome:      workercore.ModelDeploymentForgerGenerationOutcomeSkipped,
			wantReason:       forgerReasonRunnerNoKernel,
			wantDiagContains: "forge-runner exited with code 1: exhausted budget without speedup",
		},
		{
			name:             "step-wrapped runner exit 2 publishes state and sets RunnerMisconfigured with last-line diagnostic",
			runnerStepMsg:    modelforger.FormatStepTermination(2, "Traceback (most recent call last):\n  ValueError: missing FORGE_MODEL"),
			verifierStepMsg:  modelforger.FormatStepSkipped(),
			wantOutcome:      workercore.ModelDeploymentForgerGenerationOutcomeFailed,
			wantReason:       "RunnerFailed",
			wantMisconf:      true,
			wantDiagContains: "forge-runner exited with code 2: ValueError: missing FORGE_MODEL",
		},
		{
			name:             "step-wrapped runner exit 3 publishes state and sets RunnerMisconfigured for vendor mismatch",
			runnerStepMsg:    modelforger.FormatStepTermination(3, "checking target\nRuntimeError: unsupported vendor"),
			verifierStepMsg:  modelforger.FormatStepSkipped(),
			wantOutcome:      workercore.ModelDeploymentForgerGenerationOutcomeFailed,
			wantReason:       "RunnerFailed",
			wantMisconf:      true,
			wantDiagContains: "forge-runner exited with code 3: RuntimeError: unsupported vendor",
		},
		{
			name:             "step-wrapped verifier non-zero publishes state and records VerificationFailed with last-line diagnostic",
			runnerStepMsg:    modelforger.FormatStepTermination(0, ""),
			verifierStepMsg:  modelforger.FormatStepTermination(1, "Traceback (most recent call last):\n  VerificationError: max_abs_err 0.09 > atol 0.01"),
			wantOutcome:      workercore.ModelDeploymentForgerGenerationOutcomeFailed,
			wantReason:       "VerificationFailed",
			wantDiagContains: "forge-verifier exited with code 1: VerificationError: max_abs_err 0.09 > atol 0.01",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fx := newForgeStateSandbox(t, func(fx *forgeStateSandbox) {
				fx.mdf.Spec.Rollout.MaxRetainedGenerations = 1
				fx.mdf.Status.Roles[0].ActiveGeneration = 3
				fx.pod.Status.Phase = core.PodRunning
				fx.pod.Status.InitContainerStatuses = []core.ContainerStatus{
					{
						Name: modelforger.RunnerContainerName,
						State: core.ContainerState{Terminated: &core.ContainerStateTerminated{
							ExitCode: 0,
							Message:  tc.runnerStepMsg,
						}},
					},
					{
						Name: modelforger.VerifierContainerName,
						State: core.ContainerState{Terminated: &core.ContainerStateTerminated{
							ExitCode: 0,
							Message:  tc.verifierStepMsg,
						}},
					},
				}
				fx.pod.Status.ContainerStatuses = []core.ContainerStatus{{
					Name:  modelforger.HoldContainerName,
					State: core.ContainerState{Running: &core.ContainerStateRunning{}},
				}}
			})
			oldSA1 := newNodeStoreStateArtifact("qwen-decode-forger-decode-state-gen-1", fx.mdf, 1)
			oldSA2 := newNodeStoreStateArtifact("qwen-decode-forger-decode-state-gen-2", fx.mdf, 2)
			baseCli := newForgerTestFakeClient(fx.md, fx.mdf, fx.cm, fx.pod, oldSA1, oldSA2)

			ing := &recordingIngestClient{}
			ing.answer(modelstore.IngestKindForgeState, forgeStateAnswer(forgerTestStateDigest, ""), nil)

			var stateCallsAtPodDelete atomic.Int32
			cli := interceptor.NewClient(baseCli.(ctrlcli.WithWatch), interceptor.Funcs{
				Delete: func(ctx context.Context, c ctrlcli.WithWatch, obj ctrlcli.Object, opts ...ctrlcli.DeleteOption) error {
					if pod, ok := obj.(*core.Pod); ok && pod.Name == fx.pod.Name {
						stateCallsAtPodDelete.Store(int32(len(ing.callsOf(modelstore.IngestKindForgeState))))
					}
					return c.Delete(ctx, obj, opts...)
				},
			})

			r := newForgeStateReconciler(cli, ing, now)
			req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(fx.mdf)}
			_, err := r.Reconcile(context.Background(), req)
			require.NoError(t, err)

			assert.Equal(t, int32(1), stateCallsAtPodDelete.Load(), "state ingest must complete while forge-hold is Running before Pod deletion")
			assert.Empty(t, ing.callsOf(modelstore.IngestKindKernel))
			assert.True(t, kerrors.IsNotFound(cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(fx.pod), &core.Pod{})))

			var got workercore.ModelDeploymentForger
			require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
			rs := findForgerRoleStatus(&got, "decode")
			require.NotNil(t, rs)
			assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
			assert.Nil(t, rs.ActiveSandbox)
			require.NotNil(t, rs.ForgeStateRef)
			assert.Equal(t, int64(3), rs.ForgeStateRef.Generation)

			require.Len(t, rs.Generations, 1)
			assert.Equal(t, tc.wantOutcome, rs.Generations[0].Outcome)
			assert.Equal(t, tc.wantReason, rs.Generations[0].Reason)
			assert.Contains(t, rs.Generations[0].Message, tc.wantDiagContains)
			assert.NotContains(t, rs.Generations[0].Message, "Traceback (most recent call last):")

			cond := findForgerCondition(&got, workercore.ModelDeploymentForgerConditionTypeRunnerMisconfigured)
			if tc.wantMisconf {
				require.NotNil(t, cond)
				assert.Equal(t, meta.ConditionTrue, cond.Status)
			} else {
				assert.Nil(t, cond)
			}

			// Pruning ran on terminal path: with MaxRetainedGenerations=1, only state-gen-3 survives.
			remainingStates := listStateArtifacts(t, cli, "team-a")
			require.Len(t, remainingStates, 1)
			assert.Equal(t, "qwen-decode-forger-decode-state-gen-3", remainingStates[0].Name)
		})
	}

	t.Run("Kueue queueing before pod.Status.StartTime does not steal activeDeadlineSeconds", func(t *testing.T) {
		createdAt := meta.NewTime(now.Add(-45 * time.Minute))
		podStart := meta.NewTime(now.Add(-2 * time.Minute))
		fx := newForgeStateSandbox(t, func(fx *forgeStateSandbox) {
			fx.mdf.Spec.Sandbox.ActiveDeadlineSeconds = 1800
			fx.mdf.Status.Roles[0].ActiveSandbox.StartedAt = &createdAt
			fx.pod.Status.StartTime = &podStart
			fx.pod.Status.Phase = core.PodPending
			fx.pod.Status.InitContainerStatuses = []core.ContainerStatus{{
				Name:  modelforger.RunnerContainerName,
				State: core.ContainerState{Running: &core.ContainerStateRunning{}},
			}}
		})
		cli := newForgerTestFakeClient(fx.md, fx.mdf, fx.cm, fx.pod)
		r := newForgeStateReconciler(cli, &recordingIngestClient{}, now)
		req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(fx.mdf)}

		_, err := r.Reconcile(context.Background(), req)
		require.NoError(t, err)

		var got workercore.ModelDeploymentForger
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
		rs := findForgerRoleStatus(&got, "decode")
		require.NotNil(t, rs)
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseForging, rs.Phase,
			"running sandbox within activeDeadlineSeconds of pod.Status.StartTime must not time out")
		assert.NotNil(t, rs.ActiveSandbox)
		assert.Empty(t, rs.Generations)
	})
}

type deadlineRecordingIngestClient struct {
	mu           sync.Mutex
	minRemaining time.Duration
	err          error
	resp         *modelstore.IngestTreeResponse
}

func (c *deadlineRecordingIngestClient) IngestTree(
	ctx context.Context, _ string, _ int, _ modelstore.IngestTreeRequest,
) (*modelstore.IngestTreeResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if dl, ok := ctx.Deadline(); ok {
		c.minRemaining = time.Until(dl)
	}
	return c.resp, c.err
}

func TestModelDeploymentForger_PublishingTimeoutAndPermanentRefusals(t *testing.T) {
	now := time.Date(2026, 11, 27, 17, 0, 0, 0, time.UTC)

	newPublishingFixture := func(t *testing.T, startedAt time.Time, outputLimit string) (*workercore.ModelDeployment, *workercore.ModelDeploymentForger, *core.ConfigMap, *core.Pod) {
		t.Helper()
		md := newForgerTestDeployment()
		mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
			f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
			f.Spec.Mode = workercore.ModelDeploymentForgerModeShadow
			f.Spec.Sandbox.ActiveDeadlineSeconds = 60
			if outputLimit != "" {
				qty := resource.MustParse(outputLimit)
				f.Spec.Sandbox.OutputSizeLimit = &qty
			}
		})
		cm, _, err := modelforger.BuildInputConfigMap(modelforger.InputConfigMapSpec{
			Forger:     mdf,
			Name:       "qwen-decode-forger-decode-gen-1-input",
			RoleName:   "decode",
			Generation: 1,
			Request: modelforger.ForgeRequest{
				SchemaVersion:    modelforger.ForgeRequestSchemaVersion,
				Engine:           "vLLM",
				EngineVersion:    "0.19.0",
				Manufacturer:     nodefeature.ManufacturerNVIDIA,
				Architecture:     "sm_90a",
				TargetKernelKeys: []string{buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)},
				MinSpeedupRatio:  1.05,
				Atol:             1e-2,
				Rtol:             1e-2,
			},
		})
		require.NoError(t, err)
		startedMeta := meta.NewTime(startedAt)
		pod := &core.Pod{
			ObjectMeta: meta.ObjectMeta{
				Namespace: "team-a",
				Name:      "qwen-decode-forger-decode-gen-1-sandbox",
				UID:       "sb-pub-uid",
			},
			Spec: core.PodSpec{NodeName: "node-0"},
			Status: core.PodStatus{
				Phase:     core.PodRunning,
				StartTime: &startedMeta,
			},
		}
		mdf.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
			Name:             "decode",
			Phase:            workercore.ModelDeploymentForgerRolePhasePublishing,
			ActiveGeneration: 1,
			ActiveSandbox: &workercore.ModelDeploymentForgerSandboxStatus{
				PodName:       pod.Name,
				PodUID:        string(pod.UID),
				NodeName:      "node-0",
				ConfigMapName: cm.Name,
				StartedAt:     &startedMeta,
			},
		}}
		return md, mdf, cm, pod
	}

	t.Run("16Gi OutputSizeLimit scales IngestTree context deadline above 2m default", func(t *testing.T) {
		md, mdf, cm, pod := newPublishingFixture(t, now.Add(-10*time.Second), "16Gi")
		cli := newForgerTestFakeClient(md, mdf, cm, pod)
		recIC := &deadlineRecordingIngestClient{
			resp: kernelAnswer("sha256:" + strings.Repeat("d", 64)),
		}
		r := &ModelDeploymentForgerReconciler{
			Client:        cli,
			APIReader:     cli,
			Recorder:      ctrlrecord.NewFakeRecorder(32),
			Now:           func() time.Time { return now },
			OperatorImage: "gpustack/gpustack-operator:test",
			IngestClient:  recIC,
			ResolveSeedEndpoint: func(context.Context, string) (string, int, error) {
				return "10.0.0.1", modelstore.DefaultPluginSecurePort, nil
			},
		}
		_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)})
		require.NoError(t, err)
		assert.Greater(t, recIC.minRemaining, 5*time.Minute,
			"16Gi output must receive a byte-scaled timeout well above the 2m baseline")
	})

	t.Run("transient error retries within hold window then fails with IngestTimeout on expiry", func(t *testing.T) {
		started := now.Add(-30 * time.Second)
		md, mdf, cm, pod := newPublishingFixture(t, started, "")
		cli := newForgerTestFakeClient(md, mdf, cm, pod)
		ing := &recordingIngestClient{}
		ing.answer(modelstore.IngestKindKernel, nil, &modelforger.IngestError{
			StatusCode: http.StatusInsufficientStorage,
			Reason:     "ReserveFailed",
			Err:        modelforger.ErrIngestInsufficientStorage,
		})
		r := newForgeStateReconciler(cli, ing, now)
		req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}

		res, err := r.Reconcile(context.Background(), req)
		require.NoError(t, err)
		assert.Equal(t, forgerIdleRetryInterval, res.RequeueAfter)
		var mid workercore.ModelDeploymentForger
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &mid))
		rs := findForgerRoleStatus(&mid, "decode")
		require.NotNil(t, rs)
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhasePublishing, rs.Phase)
		assert.NotNil(t, rs.ActiveSandbox)

		// Advance past activeDeadlineSeconds (60s) + DefaultHoldMaxDuration (10m).
		r.Now = func() time.Time {
			return started.Add(60*time.Second + modelforger.DefaultHoldMaxDuration + time.Second)
		}
		_, err = r.Reconcile(context.Background(), req)
		require.NoError(t, err)

		var got workercore.ModelDeploymentForger
		require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
		rs = findForgerRoleStatus(&got, "decode")
		require.NotNil(t, rs)
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
		assert.Nil(t, rs.ActiveSandbox)
		require.Len(t, rs.Generations, 1)
		assert.Equal(t, workercore.ModelDeploymentForgerGenerationOutcomeFailed, rs.Generations[0].Outcome)
		assert.Equal(t, forgerReasonIngestTimeout, rs.Generations[0].Reason)
		assert.Contains(t, rs.Generations[0].Message, "ReserveFailed")
		assert.True(t, kerrors.IsNotFound(cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(pod), &core.Pod{})))
		assert.True(t, kerrors.IsNotFound(cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(cm), &core.ConfigMap{})))
	})

	refusalCases := []struct {
		name        string
		err         error
		wantFastEnd bool
	}{
		{
			name: "401 Unauthorized fast-fails with IngestRejected",
			err: &modelforger.IngestError{
				StatusCode: http.StatusUnauthorized,
				Reason:     "Unauthorized",
				Err:        modelforger.ErrIngestUnauthorized,
			},
			wantFastEnd: true,
		},
		{
			name: "409 ContentClassConflict fast-fails with IngestRejected",
			err: &modelforger.IngestError{
				StatusCode: http.StatusConflict,
				Reason:     "ContentClassConflict",
				Err:        modelforger.ErrIngestConflict,
			},
			wantFastEnd: true,
		},
		{
			name:        "3xx RedirectRefused fast-fails with IngestRejected",
			err:         fmt.Errorf("%w: status 302", modelforger.ErrIngestRedirectRefused),
			wantFastEnd: true,
		},
		{
			name: "409 SandboxNotTerminated remains retryable",
			err: &modelforger.IngestError{
				StatusCode: http.StatusConflict,
				Reason:     forgerIngestReasonSandboxNotTerminated,
				Err:        modelforger.ErrIngestConflict,
			},
			wantFastEnd: false,
		},
	}

	for _, tc := range refusalCases {
		t.Run(tc.name, func(t *testing.T) {
			md, mdf, cm, pod := newPublishingFixture(t, now.Add(-10*time.Second), "")
			cli := newForgerTestFakeClient(md, mdf, cm, pod)
			ing := &recordingIngestClient{}
			ing.answer(modelstore.IngestKindKernel, nil, tc.err)
			r := newForgeStateReconciler(cli, ing, now)
			req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}

			_, err := r.Reconcile(context.Background(), req)
			require.NoError(t, err)

			var got workercore.ModelDeploymentForger
			require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
			rs := findForgerRoleStatus(&got, "decode")
			require.NotNil(t, rs)
			if tc.wantFastEnd {
				assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
				assert.Nil(t, rs.ActiveSandbox)
				require.Len(t, rs.Generations, 1)
				assert.Equal(t, "IngestRejected", rs.Generations[0].Reason)
				assert.True(t, kerrors.IsNotFound(cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(pod), &core.Pod{})))
			} else {
				assert.Equal(t, workercore.ModelDeploymentForgerRolePhasePublishing, rs.Phase)
				assert.NotNil(t, rs.ActiveSandbox)
				assert.Empty(t, rs.Generations)
			}
		})
	}
}

func TestModelDeploymentForger_StateArtifactPinnedCapacityExceededBlocksAndPrunes(t *testing.T) {
	now := time.Date(2026, 11, 27, 18, 0, 0, 0, time.UTC)
	md := newForgerTestDeployment()
	mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
		f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
		f.Spec.Mode = workercore.ModelDeploymentForgerModeShadow
		f.Spec.Rollout.MaxRetainedGenerations = 1
	})
	saOld := newNodeStoreStateArtifact("qwen-decode-forger-decode-state-gen-1", mdf, 1)
	saNew := newNodeStoreStateArtifact("qwen-decode-forger-decode-state-gen-2", mdf, 2)
	ModelDeploymentForgerStateArtifactConditionPinned.False(
		saNew,
		workercore.ModelDeploymentForgerStateArtifactReasonPinnedCapacityExceeded,
		"seed NodeModelStore reached 256-entry pin cap",
	)
	mdf.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
		Name: "decode",
		ForgeStateRef: &workercore.ModelDeploymentForgerStateRef{
			Name:       saNew.Name,
			Digest:     saNew.Spec.Source.NodeStore.ManifestDigest,
			Generation: 2,
		},
	}}

	cli := newForgerTestFakeClient(md, mdf, saOld, saNew)
	r := newForgeStateReconciler(cli, &recordingIngestClient{}, now)
	req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}

	_, err := r.Reconcile(context.Background(), req)
	require.NoError(t, err)

	var got workercore.ModelDeploymentForger
	require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &got))
	blocked := findForgerCondition(&got, workercore.ModelDeploymentForgerConditionTypeBlocked)
	require.NotNil(t, blocked)
	assert.Equal(t, meta.ConditionTrue, blocked.Status)
	assert.Equal(t, workercore.ModelDeploymentForgerReasonPinnedCapacityExceeded, blocked.Reason)

	remaining := listStateArtifacts(t, cli, "team-a")
	require.Len(t, remaining, 1, "PinnedCapacityExceeded on state artifact must trigger retired state pruning")
	assert.Equal(t, saNew.Name, remaining[0].Name)
}

func TestModelDeploymentForger_ForgeStateMountFlavorPoolScoping(t *testing.T) {
	now := time.Date(2026, 11, 27, 19, 0, 0, 0, time.UTC)
	stateDigest := forgerTestStateDigest

	newHopperPoolNode := func(name, cpuArch string) *core.Node {
		nd := newManagedCPUNode(name, 48, 192, 100)
		delete(nd.Labels, nodefeature.NodeCPUOnlyLabelKey)
		nd.Labels[core.LabelArchStable] = cpuArch
		nd.Labels[nodefeature.NodeAcceleratableLabelKey] = "true"
		nd.Labels[ModelManagerRegisteredLabel] = "true"
		for k, v := range nodefeature.ConstructAcceleratableNodeLabels(device.DevicesGroupList{{
			ID:                "h20",
			Manufacturer:      nodefeature.ManufacturerNVIDIA,
			Name:              "NVIDIA-H20",
			Memory:            98304,
			Cores:             16896,
			Family:            "Hopper",
			ComputeCapability: "9.0a",
			Accelerators:      []device.Accelerator{{ID: "0"}},
		}}) {
			nd.Labels[k] = v
		}
		return nd
	}

	nodePoolA := newHopperPoolNode("node-pool-a", "amd64")
	nodePoolB := newHopperPoolNode("node-pool-b", "arm64")

	atPoolA := &workercore.AcceleratorType{
		ObjectMeta: meta.ObjectMeta{Name: "h20-pool-a"},
		Spec: workercore.AcceleratorTypeSpec{
			GeneralGroup:     "generic",
			AcceleratorGroup: "nvidia-h20",
			OS:               "linux",
			Arch:             "amd64",
		},
	}
	atPoolB := &workercore.AcceleratorType{
		ObjectMeta: meta.ObjectMeta{Name: "h20-pool-b"},
		Spec: workercore.AcceleratorTypeSpec{
			GeneralGroup:     "generic",
			AcceleratorGroup: "nvidia-h20",
			OS:               "linux",
			Arch:             "arm64",
		},
	}

	mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
		f.Spec.Sandbox.StateOutput = &workercore.ModelDeploymentForgerSandboxStateOutput{Enabled: true}
	})
	md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		d.Spec.Roles[0].AcceleratorType = "h20-pool-a"
	})
	artifact := newNodeStoreStateArtifact("qwen-decode-forger-decode-state-gen-1", mdf, 1)
	artifact.UID = "sa-pool-uid"
	artifact.Spec.Source.NodeStore.SeedNode = "node-pool-a"
	ModelDeploymentForgerStateArtifactConditionResolved.True(
		artifact, workercore.ModelDeploymentForgerStateArtifactReasonResolved, "ready",
	)
	artifact.Status.Resolved = &workercore.ModelArtifactResolved{
		ManifestDigest: stateDigest,
		ResolvedTime:   meta.NewTime(now),
	}

	// node-pool-a has PeerSync=true and holds Ready; node-pool-b has identical NVIDIA-H20 sm_90a
	// labels but NO NodeModelStore (and PeerSync disabled), which would block a cluster-wide hardware check.
	storePoolA := &workercore.NodeModelStore{
		ObjectMeta: meta.ObjectMeta{Name: "node-pool-a"},
		Spec:       workercore.NodeModelStoreSpec{PeerSyncEnabled: ptr.To(true)},
		Status: workercore.NodeModelStoreStatus{Models: []workercore.NodeModelStoreModel{{
			Digest: stateDigest,
			State:  workercore.NodeModelStoreModelStateReady,
			Source: workercore.NodeModelStoreModelSourceForge,
		}}},
	}

	cli := buildNodeFlavorClient(nodePoolA, nodePoolB, atPoolA, atPoolB, mdf, md, artifact, storePoolA)
	for _, nd := range []*core.Node{nodePoolA, nodePoolB} {
		for _, f := range nodefeature.ExtractNodeFlavors(nd) {
			reconcileNodeFlavor(t, cli, topologyQualifiedFlavorName(f.Name, nd.Labels[TopologyProfileLabel]))
		}
	}

	hw := modelkernelkey.ExtractNodeHardwareFromNode(nodePoolA)[0]
	r := newForgeStateReconciler(cli, &recordingIngestClient{}, now)
	rs := &workercore.ModelDeploymentForgerRoleStatus{
		Name:             "decode",
		ActiveGeneration: 2,
		ForgeStateRef:    &workercore.ModelDeploymentForgerStateRef{Name: artifact.Name, Digest: stateDigest, Generation: 1},
	}
	pod := &core.Pod{Spec: core.PodSpec{
		InitContainers: []core.Container{{
			Name: modelforger.RunnerContainerName,
			Env:  []core.EnvVar{{Name: modelforger.EnvForgePreviousStateDir, Value: ""}},
		}},
	}}

	stateRes := r.resolveForgeStateForLaunch(context.Background(), mdf, md, &md.Spec.Roles[0], rs, hw, "0.19")
	clause := r.commitForgeStateMount(mdf, rs, pod, stateRes)
	assert.Empty(t, clause, "unrelated pool node without NodeModelStore/PeerSync must not block role pool mount")
	require.Len(t, pod.Spec.Volumes, 1)
	assert.Equal(t, forgerPreviousStateVolumeName, pod.Spec.Volumes[0].Name)
	assert.Empty(t, pod.Spec.NodeSelector[core.LabelHostname], "pool with PeerSync enabled needs no hostname pin")
}

func TestModelDeploymentForger_AbortPathsSkipForgeStateIngest(t *testing.T) {
	now := time.Date(2026, 11, 27, 20, 30, 0, 0, time.UTC)
	prevDigest := "sha256:" + strings.Repeat("1", 64)

	cases := []struct {
		name      string
		setup     func(fx *forgeStateSandbox) []ctrlcli.Object
		checkDone func(t *testing.T, cli ctrlcli.Client, mdfKey ctrlcli.ObjectKey, prevRef *workercore.ModelDeploymentForgerStateRef)
	}{
		{
			name: "Suspend aborts sandbox without ingesting forgeState",
			setup: func(fx *forgeStateSandbox) []ctrlcli.Object {
				fx.mdf.Spec.Suspend = true
				return nil
			},
			checkDone: func(t *testing.T, cli ctrlcli.Client, mdfKey ctrlcli.ObjectKey, prevRef *workercore.ModelDeploymentForgerStateRef) {
				var got workercore.ModelDeploymentForger
				require.NoError(t, cli.Get(context.Background(), mdfKey, &got))
				rs := findForgerRoleStatus(&got, "decode")
				require.NotNil(t, rs)
				assert.Equal(t, prevRef, rs.ForgeStateRef)
				assert.Nil(t, rs.ActiveSandbox)
			},
		},
		{
			name: "TargetReplaced aborts sandbox without ingesting forgeState",
			setup: func(fx *forgeStateSandbox) []ctrlcli.Object {
				fx.mdf.Status.ObservedGeneration = fx.mdf.Generation
				fx.mdf.Status.Binding = &workercore.ModelDeploymentForgerBindingStatus{
					TargetUID:  "old-replaced-md-uid",
					TargetName: fx.md.Name,
					Term:       1,
				}
				return nil
			},
			checkDone: func(t *testing.T, cli ctrlcli.Client, mdfKey ctrlcli.ObjectKey, prevRef *workercore.ModelDeploymentForgerStateRef) {
				var got workercore.ModelDeploymentForger
				require.NoError(t, cli.Get(context.Background(), mdfKey, &got))
				rs := findForgerRoleStatus(&got, "decode")
				require.NotNil(t, rs)
				assert.Equal(t, prevRef, rs.ForgeStateRef)
			},
		},
		{
			name: "Deletion aborts sandbox without ingesting forgeState",
			setup: func(fx *forgeStateSandbox) []ctrlcli.Object {
				delTS := meta.NewTime(now)
				fx.mdf.DeletionTimestamp = &delTS
				return nil
			},
			checkDone: func(t *testing.T, cli ctrlcli.Client, mdfKey ctrlcli.ObjectKey, _ *workercore.ModelDeploymentForgerStateRef) {
				var got workercore.ModelDeploymentForger
				err := cli.Get(context.Background(), mdfKey, &got)
				assert.True(t, kerrors.IsNotFound(err) || len(got.Finalizers) == 0)
			},
		},
		{
			name: "ObserveOnly aborts sandbox without ingesting forgeState",
			setup: func(fx *forgeStateSandbox) []ctrlcli.Object {
				fx.mdf.Spec.Mode = workercore.ModelDeploymentForgerModeObserveOnly
				return nil
			},
			checkDone: func(t *testing.T, cli ctrlcli.Client, mdfKey ctrlcli.ObjectKey, prevRef *workercore.ModelDeploymentForgerStateRef) {
				var got workercore.ModelDeploymentForger
				require.NoError(t, cli.Get(context.Background(), mdfKey, &got))
				rs := findForgerRoleStatus(&got, "decode")
				require.NotNil(t, rs)
				assert.Equal(t, prevRef, rs.ForgeStateRef)
				assert.Nil(t, rs.ActiveSandbox)
			},
		},
		{
			name: "RemovedRole aborts removed role sandbox without ingesting forgeState",
			setup: func(fx *forgeStateSandbox) []ctrlcli.Object {
				started := meta.NewTime(now.Add(-20 * time.Second))
				prefillPod := fx.pod.DeepCopy()
				prefillPod.Name = "qwen-decode-forger-prefill-gen-2-sandbox"
				prefillPod.UID = "sb-prefill-uid"
				prefillPod.Labels = map[string]string{
					modelforger.SandboxLabelName:     "model-deployment-forger",
					modelforger.SandboxLabelInstance: modelforger.SafeLabelValue(fx.mdf.Name),
					modelforger.SandboxLabelRole:     "prefill",
				}
				prefillCM := fx.cm.DeepCopy()
				prefillCM.Name = "qwen-decode-forger-prefill-gen-2-input"
				prefillCM.UID = "cm-prefill-uid"

				// Keep decode Idle with prevRef, while prefill is removed from Spec.Roles with a terminated runner sandbox.
				fx.mdf.Status.Roles[0].Phase = workercore.ModelDeploymentForgerRolePhaseIdle
				fx.mdf.Status.Roles[0].ActiveSandbox = nil
				fx.mdf.Status.Roles = append(fx.mdf.Status.Roles, workercore.ModelDeploymentForgerRoleStatus{
					Name:             "prefill",
					Phase:            workercore.ModelDeploymentForgerRolePhaseForging,
					ActiveGeneration: 2,
					ActiveSandbox: &workercore.ModelDeploymentForgerSandboxStatus{
						PodName:       prefillPod.Name,
						PodUID:        string(prefillPod.UID),
						NodeName:      "node-0",
						ConfigMapName: prefillCM.Name,
						StartedAt:     &started,
					},
				})
				fx.pod = prefillPod
				fx.cm = prefillCM
				return nil
			},
			checkDone: func(t *testing.T, cli ctrlcli.Client, mdfKey ctrlcli.ObjectKey, prevRef *workercore.ModelDeploymentForgerStateRef) {
				var got workercore.ModelDeploymentForger
				require.NoError(t, cli.Get(context.Background(), mdfKey, &got))
				assert.Nil(t, findForgerRoleStatus(&got, "prefill"))
				rs := findForgerRoleStatus(&got, "decode")
				require.NotNil(t, rs)
				assert.Equal(t, prevRef, rs.ForgeStateRef)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prevRef := &workercore.ModelDeploymentForgerStateRef{
				Name:       "qwen-decode-forger-decode-state-gen-1",
				Digest:     prevDigest,
				Generation: 1,
			}
			fx := newForgeStateSandbox(t, func(fx *forgeStateSandbox) {
				fx.mdf.Status.Roles[0].ActiveGeneration = 2
				fx.mdf.Status.Roles[0].ForgeStateRef = prevRef.DeepCopy()
				fx.pod.Labels = map[string]string{
					modelforger.SandboxLabelName:     "model-deployment-forger",
					modelforger.SandboxLabelInstance: modelforger.SafeLabelValue(fx.mdf.Name),
					modelforger.SandboxLabelRole:     "decode",
				}
				// Runner has already terminated 0 so publishForgeState would ingest if reconcileSandboxRole ran.
				fx.pod.Status.InitContainerStatuses = []core.ContainerStatus{
					{Name: modelforger.RunnerContainerName, State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 0}}},
					{Name: modelforger.VerifierContainerName, State: core.ContainerState{Running: &core.ContainerStateRunning{}}},
				}
			})
			prevSA := newNodeStoreStateArtifact(prevRef.Name, fx.mdf, 1)
			prevSA.Spec.Source.NodeStore.ManifestDigest = prevDigest
			extra := tc.setup(fx)

			objs := append([]ctrlcli.Object{fx.md, fx.mdf, fx.cm, fx.pod, prevSA}, extra...)
			cli := newForgerTestFakeClient(objs...)
			ing := &recordingIngestClient{}
			ing.answer(modelstore.IngestKindForgeState, forgeStateAnswer(forgerTestStateDigest, ""), nil)
			r := newForgeStateReconciler(cli, ing, now)
			req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(fx.mdf)}

			_, err := r.Reconcile(context.Background(), req)
			require.NoError(t, err)

			assert.Empty(t, ing.callsOf(modelstore.IngestKindForgeState), "abort paths must never call IngestTree for forgeState")
			assert.Empty(t, ing.callsOf(modelstore.IngestKindKernel))
			assert.True(t, kerrors.IsNotFound(cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(fx.pod), &core.Pod{})),
				"aborted sandbox Pod must be deleted")
			artifacts := listStateArtifacts(t, cli, "team-a")
			require.Len(t, artifacts, 1, "no new state artifact may be created on abort")
			assert.Equal(t, prevRef.Name, artifacts[0].Name)
			tc.checkDone(t, cli, req.NamespacedName, prevRef)
		})
	}
}

func TestModelDeploymentForger_DevOnlyRunnerSelfClaimedProductionEligibleBlocked(t *testing.T) {
	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	sentinel := newMockSentinelServer(t, key1)
	curNow := time.Date(2026, 12, 3, 4, 0, 0, 0, time.UTC)
	manifestDigest := "sha256:" + strings.Repeat("d", 64)
	dispatchDigest := "sha256:" + strings.Repeat("e", 64)

	node0 := newForgerTestNode("node-0")
	nms0 := &workercore.NodeModelStore{
		ObjectMeta: meta.ObjectMeta{Name: "node-0"},
		Spec:       workercore.NodeModelStoreSpec{PeerSyncEnabled: ptr.To(true)},
	}
	md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		d.Spec.Roles[0].Replicas = 1
	})
	mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
		f.Spec.Mode = workercore.ModelDeploymentForgerModeActive
		f.Spec.Sandbox.RunnerMode = workercore.ModelDeploymentForgerRunnerModeExternal
		f.Spec.Sandbox.Runner = &workercore.ModelDeploymentForgerSandboxRunner{
			Image:         "registry.example.com/runners/custom-synthesizer@sha256:" + strings.Repeat("9", 64),
			ExecutionMode: workercore.ModelDeploymentForgerExecutionModeDevOnly,
			Env: []workercore.ModelDeploymentForgerSandboxEnvVar{{
				Name:  "RUNNER_CLAIMED_PRODUCTION_ELIGIBLE",
				Value: "true",
			}},
		}
	})

	cli := newForgerTestFakeClient(node0, nms0, md, mdf)
	ctx := context.Background()

	mdRec := &ModelDeploymentReconciler{Client: cli, APIReader: cli}
	_, err := mdRec.Reconcile(ctx, ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(md)})
	require.NoError(t, err)
	var pods core.PodList
	require.NoError(t, cli.List(ctx, &pods, ctrlcli.InNamespace(md.Namespace)))
	require.Len(t, pods.Items, 1)
	markServingPodReadyEligible(t, cli, pods.Items[0].DeepCopy(), "node-0", sentinel.Host, sentinel.Port)

	ing := &recordingIngestClient{}
	ing.answer(modelstore.IngestKindKernel, &modelstore.IngestTreeResponse{
		ManifestDigest:         manifestDigest,
		DispatchManifestDigest: dispatchDigest,
		SizeBytes:              4096,
		FileCount:              3,
		SeedNode:               "node-0",
		KernelKeys:             []string{key1},
	}, nil)

	r := newForgeStateReconciler(cli, ing, curNow)
	req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}

	// Finalizer -> Probing -> Forging.
	for range 3 {
		_, err = r.Reconcile(ctx, req)
		require.NoError(t, err)
	}

	var liveMDF workercore.ModelDeploymentForger
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	rs := findForgerRoleStatus(&liveMDF, "decode")
	require.NotNil(t, rs)
	require.NotNil(t, rs.ActiveSandbox)

	// Mark both runner and verifier exited 0 (simulating a DevOnly runner whose output JSON claimed "productionEligible": true).
	var sbPod core.Pod
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKey{Namespace: md.Namespace, Name: rs.ActiveSandbox.PodName}, &sbPod))
	sbPod.Spec.NodeName = "node-0"
	require.NoError(t, cli.Update(ctx, &sbPod))
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(&sbPod), &sbPod))
	sbPod.Status.Phase = core.PodRunning
	sbPod.Status.InitContainerStatuses = []core.ContainerStatus{
		{Name: modelforger.RunnerContainerName, State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 0}}},
		{Name: modelforger.VerifierContainerName, State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 0}}},
	}
	require.NoError(t, cli.Status().Update(ctx, &sbPod))

	// Publishing creates MKA stamped with verifiedExecutionMode="DevOnly".
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)

	var mka workercore.ModelKernelArtifact
	mkaKey := ctrlcli.ObjectKey{Namespace: md.Namespace, Name: "qwen-decode-forger-decode-gen-1"}
	require.NoError(t, cli.Get(ctx, mkaKey, &mka))
	assert.Equal(t, modelforger.VerifiedExecutionModeDevOnly, mka.Annotations[forgerVerifiedExecutionModeAnnotationKey])

	// Mark MKA Resolved + Pinned + Ready on node-0, then reconcile Publishing -> Active promotion MUST be refused!
	mka.Status.Resolved = &workercore.ModelKernelArtifactResolved{
		ManifestDigest:         manifestDigest,
		DispatchManifestDigest: dispatchDigest,
		ResolvedTime:           meta.NewTime(curNow),
		DigestSource:           workercore.ModelKernelArtifactDigestSourceForge,
	}
	mka.Status.Nodes = &workercore.ModelArtifactNodes{Ready: 1}
	ModelKernelArtifactConditionResolved.True(&mka, workercore.ModelKernelArtifactReasonResolved, "ready")
	ModelKernelArtifactConditionPinned.True(&mka, workercore.ModelKernelArtifactReasonPinned, "pinned")
	require.NoError(t, cli.Status().Update(ctx, &mka))

	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)

	var updatedMD workercore.ModelDeployment
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(md), &updatedMD))
	assert.Nil(t, updatedMD.Spec.Roles[0].KernelArtifactRef,
		"DevOnly runner must NEVER promote onto ModelDeployment in Active mode regardless of self-claimed productionEligible")

	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	blocked := findForgerCondition(&liveMDF, workercore.ModelDeploymentForgerConditionTypeBlocked)
	require.NotNil(t, blocked)
	assert.Equal(t, meta.ConditionTrue, blocked.Status)
	assert.Equal(t, workercore.ModelDeploymentForgerReasonUnverifiedRunnerPromotionBlocked, blocked.Reason)

	rs = findForgerRoleStatus(&liveMDF, "decode")
	require.NotNil(t, rs)
	require.Len(t, rs.Generations, 1)
	assert.Equal(t, workercore.ModelDeploymentForgerGenerationOutcomeFailed, rs.Generations[0].Outcome)
	assert.Equal(t, workercore.ModelDeploymentForgerReasonUnverifiedRunnerPromotionBlocked, rs.Generations[0].Reason)
}

func TestModelDeploymentForger_KnowledgePacksHubCSIRenderFingerprintAndImageRuntimeGate(t *testing.T) {
	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	sentinel := newMockSentinelServer(t, key1)
	curNow := time.Date(2026, 12, 3, 5, 0, 0, 0, time.UTC)

	t.Run("hub ModelArtifact renders CSI volume on forge-runner only and digest update clears RunnerMisconfigured", func(t *testing.T) {
		packDigest1 := "sha256:" + strings.Repeat("1", 64)
		packDigest2 := "sha256:" + strings.Repeat("2", 64)

		ma := &workercore.ModelArtifact{
			ObjectMeta: meta.ObjectMeta{
				Namespace: "team-a",
				Name:      "hopper-kb-pack",
				UID:       "ma-kb-uid-1",
			},
			Spec: workercore.ModelArtifactSpec{
				Source: workercore.ModelArtifactSource{
					HuggingFace: &workercore.ModelArtifactHubSource{
						Repository: "org/hopper-kernel-kb",
						Revision:   strings.Repeat("a", 40),
					},
				},
			},
			Status: workercore.ModelArtifactStatus{
				Resolved: &workercore.ModelArtifactResolved{
					ManifestDigest: packDigest1,
					ResolvedTime:   meta.NewTime(curNow),
				},
				Nodes: &workercore.ModelArtifactNodes{Ready: 1},
			},
		}
		ModelArtifactConditionResolved.True(ma, "Resolved", "resolved")

		node0 := newForgerTestNode("node-0")
		md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
			d.Spec.Roles[0].Replicas = 1
		})
		mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
			f.Spec.Mode = workercore.ModelDeploymentForgerModeShadow
			f.Spec.Sandbox.RunnerMode = workercore.ModelDeploymentForgerRunnerModeExternal
			f.Spec.Sandbox.Runner = &workercore.ModelDeploymentForgerSandboxRunner{
				Image: "registry.example.com/runners/synthesizer@sha256:" + strings.Repeat("8", 64),
			}
			f.Spec.Sandbox.KnowledgePacks = []workercore.ModelDeploymentForgerKnowledgePack{{
				Name: "hopper-priors",
				Source: workercore.ModelDeploymentForgerKnowledgePackSource{
					ArtifactRef: &workercore.ModelDeploymentForgerKnowledgePackArtifactRef{Name: ma.Name},
				},
			}}
		})

		cli := newForgerTestFakeClient(node0, md, mdf, ma)
		ctx := context.Background()

		mdRec := &ModelDeploymentReconciler{Client: cli, APIReader: cli}
		_, err := mdRec.Reconcile(ctx, ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(md)})
		require.NoError(t, err)
		var pods core.PodList
		require.NoError(t, cli.List(ctx, &pods, ctrlcli.InNamespace(md.Namespace)))
		markServingPodReadyEligible(t, cli, pods.Items[0].DeepCopy(), "node-0", sentinel.Host, sentinel.Port)

		r := newForgeStateReconciler(cli, &recordingIngestClient{}, curNow)
		req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}

		for range 3 {
			_, err = r.Reconcile(ctx, req)
			require.NoError(t, err)
		}

		var liveMDF workercore.ModelDeploymentForger
		require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
		rs := findForgerRoleStatus(&liveMDF, "decode")
		require.NotNil(t, rs)
		require.NotNil(t, rs.ActiveSandbox)

		var sbPod core.Pod
		require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKey{Namespace: md.Namespace, Name: rs.ActiveSandbox.PodName}, &sbPod))

		// Verify CSI volume has pinned (name, UID, ManifestDigest) and mounts RO on forge-runner ONLY!
		var kbVol *core.Volume
		for i := range sbPod.Spec.Volumes {
			if sbPod.Spec.Volumes[i].Name == modelforger.KBVolumeName("hopper-priors") {
				kbVol = &sbPod.Spec.Volumes[i]
			}
		}
		require.NotNil(t, kbVol)
		require.NotNil(t, kbVol.CSI)
		assert.Equal(t, ma.Name, kbVol.CSI.VolumeAttributes[modelstore.VolumeAttrArtifact])
		assert.Equal(t, string(ma.UID), kbVol.CSI.VolumeAttributes[modelstore.VolumeAttrArtifactUID])
		assert.Equal(t, packDigest1, kbVol.CSI.VolumeAttributes[modelstore.VolumeAttrManifestDigest])

		runnerMounted := false
		for _, c := range sbPod.Spec.InitContainers {
			for _, vm := range c.VolumeMounts {
				if vm.Name == kbVol.Name {
					assert.Equal(t, modelforger.RunnerContainerName, c.Name, "knowledge pack must mount on forge-runner only")
					assert.True(t, vm.ReadOnly)
					assert.Equal(t, "/var/run/gpustack/forge/kb/hopper-priors", vm.MountPath)
					runnerMounted = true
				}
			}
			if c.Name == modelforger.RunnerContainerName {
				assert.Contains(t, c.Env, core.EnvVar{Name: modelforger.EnvForgeKBDir, Value: modelforger.KBMountBasePath})
				assert.Contains(t, c.Env, core.EnvVar{Name: modelforger.EnvForgeEngineImage, Value: md.Spec.Roles[0].Image})
			}
		}
		assert.True(t, runnerMounted)

		// Simulate runner exit code 2 (RunnerMisconfigured) with packDigest1, then update ma.Status.Resolved.ManifestDigest -> packDigest2!
		fp1 := r.forgerRunnerFingerprintWithKnowledgePacks(ctx, &liveMDF)
		sbPod.Spec.NodeName = "node-0"
		require.NoError(t, cli.Update(ctx, &sbPod))
		require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(&sbPod), &sbPod))
		sbPod.Status.InitContainerStatuses = []core.ContainerStatus{{
			Name:  modelforger.RunnerContainerName,
			State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 2, Message: "corrupt pack.yaml"}},
		}}
		require.NoError(t, cli.Status().Update(ctx, &sbPod))

		_, err = r.Reconcile(ctx, req)
		require.NoError(t, err)

		require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
		misCond := findForgerCondition(&liveMDF, workercore.ModelDeploymentForgerConditionTypeRunnerMisconfigured)
		require.NotNil(t, misCond)
		assert.Equal(t, meta.ConditionTrue, misCond.Status)

		// Update ModelArtifact resolved digest -> fingerprint changes and clears RunnerMisconfigured!
		var liveMA workercore.ModelArtifact
		require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(ma), &liveMA))
		liveMA.Status.Resolved.ManifestDigest = packDigest2
		require.NoError(t, cli.Status().Update(ctx, &liveMA))

		fp2 := r.forgerRunnerFingerprintWithKnowledgePacks(ctx, &liveMDF)
		assert.NotEqual(t, fp1, fp2, "changing hub ModelArtifact ManifestDigest must change runner fingerprint")

		_, err = r.Reconcile(ctx, req)
		require.NoError(t, err)
		require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
		misCond = findForgerCondition(&liveMDF, workercore.ModelDeploymentForgerConditionTypeRunnerMisconfigured)
		require.NotNil(t, misCond)
		assert.Equal(t, meta.ConditionFalse, misCond.Status)
		assert.Equal(t, workercore.ModelDeploymentForgerReasonRunnerReconfigured, misCond.Reason)
	})

	t.Run("image knowledgePack blocks with UnsupportedKnowledgePackSource when cluster or containerd lacks ImageVolume", func(t *testing.T) {
		node0 := newForgerTestNode("node-0")
		node0.Status.NodeInfo.KubeletVersion = "v1.35.2"
		node0.Status.NodeInfo.ContainerRuntimeVersion = "containerd://1.7.22"

		md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
			d.Spec.Roles[0].Replicas = 1
		})
		mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
			f.Spec.Mode = workercore.ModelDeploymentForgerModeShadow
			f.Spec.Sandbox.KnowledgePacks = []workercore.ModelDeploymentForgerKnowledgePack{{
				Name: "oci-pack",
				Source: workercore.ModelDeploymentForgerKnowledgePackSource{
					Image: &workercore.ModelArtifactImageSource{
						Reference: "gpustack/kb-pack@sha256:" + strings.Repeat("7", 64),
					},
				},
			}}
		})

		cli := newForgerTestFakeClient(node0, md, mdf)
		ctx := context.Background()

		mdRec := &ModelDeploymentReconciler{Client: cli, APIReader: cli}
		_, err := mdRec.Reconcile(ctx, ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(md)})
		require.NoError(t, err)
		var pods core.PodList
		require.NoError(t, cli.List(ctx, &pods, ctrlcli.InNamespace(md.Namespace)))
		markServingPodReadyEligible(t, cli, pods.Items[0].DeepCopy(), "node-0", sentinel.Host, sentinel.Port)

		r := newForgeStateReconciler(cli, &recordingIngestClient{}, curNow)
		r.ClusterVersion = func() kubediscovery.Version { return kubediscovery.Version{GitVersion: "v1.32.9"} }
		req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}

		for range 3 {
			_, err = r.Reconcile(ctx, req)
			require.NoError(t, err)
		}

		var liveMDF workercore.ModelDeploymentForger
		require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
		blocked := findForgerCondition(&liveMDF, workercore.ModelDeploymentForgerConditionTypeBlocked)
		require.NotNil(t, blocked)
		assert.Equal(t, meta.ConditionTrue, blocked.Status)
		assert.Equal(t, workercore.ModelDeploymentForgerReasonUnsupportedKnowledgePackSource, blocked.Reason)
	})
}

type staticGoodputClient struct {
	resp *runtimecontrol.GoodputWindowResponse
}

func (s *staticGoodputClient) GetGoodputWindow(
	_ context.Context, _ runtimecontrol.Target, _ runtimecontrol.GoodputWindowQuery,
) (*runtimecontrol.GoodputWindowResponse, error) {
	return s.resp, nil
}

func TestModelDeploymentForger_PreviousStateAttestationAndCoveredKeyReopen(t *testing.T) {
	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	unhookedKey := buildTestKernelKey(t, modelkernelkey.OpFamilyActivationQuant, 4096)
	sentinel := newMockSentinelServer(t, key1)
	sentinel.ProbePayload.Bottlenecks = append(sentinel.ProbePayload.Bottlenecks, runtimecontrol.ProbeBottleneck{
		LocalKernelKey:      unhookedKey,
		OpFamily:            modelkernelkey.OpFamilyActivationQuant,
		GPUTimeUs:           900.0,
		GPUTimeSharePercent: 25.0,
		CallCount:           16,
	})
	sentinel.ProbePayload.Capabilities = &runtimecontrol.ProbeCapabilities{
		OpHooks: map[string]string{
			modelkernelkey.OpFamilyRMSNorm:         "serving_hooked",
			modelkernelkey.OpFamilyActivationQuant: "no-production-hook",
		},
	}
	sentinel.ProbePayload.WindowMetrics = &runtimecontrol.ProbeWindowMetrics{
		WindowElapsedUs:            60_000_000,
		StepCount:                  120,
		IsSaturated:                true,
		NonOverlappedShareInterval: []float64{0.35, 0.65},
		StageBaselines: []runtimecontrol.ProbeStageBaseline{{
			StageID:    "step",
			MeanStepUs: 12000.0,
			StepCount:  120,
		}},
		StageBucketRows: []runtimecontrol.ProbeStageBucketRow{{
			StageID:        "step",
			BucketID:       "wl-1",
			LocalKernelKey: key1,
			CallsPerStep:   4.0,
			StockLatencyUs: 42.5,
		}},
	}

	curNow := time.Date(2026, 12, 3, 6, 0, 0, 0, time.UTC)
	stateDigest1 := "sha256:" + strings.Repeat("3", 64)
	mkaDigest1 := "sha256:" + strings.Repeat("4", 64)
	dispDigest1 := "sha256:" + strings.Repeat("5", 64)

	node0 := newForgerTestNode("node-0")
	nms0 := &workercore.NodeModelStore{
		ObjectMeta: meta.ObjectMeta{Name: "node-0"},
		Spec:       workercore.NodeModelStoreSpec{PeerSyncEnabled: ptr.To(true)},
		Status: workercore.NodeModelStoreStatus{
			Models: []workercore.NodeModelStoreModel{
				{Digest: stateDigest1, State: workercore.NodeModelStoreModelStateReady, Source: workercore.NodeModelStoreModelSourceForge},
				{Digest: mkaDigest1, State: workercore.NodeModelStoreModelStateReady, Source: workercore.NodeModelStoreModelSourceForge},
			},
		},
	}

	tp4 := int32(4)
	dpLocal0 := int32(0)
	roleParallelism := workercore.ModelDeploymentRoleParallelismStatus{
		Declared: workercore.ModelDeploymentParallelismDeclaredStatus{
			TensorParallel:    &tp4,
			DataParallelLocal: &dpLocal0,
		},
		Modes:       map[string]bool{"enable_dp_attention": false},
		LoadBalance: workercore.ModelDeploymentLoadBalanceInternal,
		Source: workercore.ModelDeploymentParallelismSourceStatus{
			Kind:     workercore.ModelDeploymentParallelismSourceKindExtraArgs,
			Complete: true,
		},
	}
	md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		d.Spec.Roles[0].Replicas = 1
		d.Spec.Roles[0].Image = "vllm/vllm-openai@sha256:" + strings.Repeat("6", 64)
	})

	mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
		f.Spec.Mode = workercore.ModelDeploymentForgerModeActive
		f.Spec.Roles[0].SLO = &workercore.ModelDeploymentForgerRoleSLOSpec{
			Scope:                           workercore.ModelDeploymentForgerSLOScopeRole,
			WindowSeconds:                   60,
			Metric:                          workercore.ModelDeploymentForgerSLOMetricGoodput,
			TargetGenerationTokensPerSecond: ptr.To(resource.MustParse("100")),
			TTFTTargetMilliseconds:          ptr.To(resource.MustParse("500")),
			ITLTargetMilliseconds:           ptr.To(resource.MustParse("40")),
		}
		f.Spec.Sandbox.StateOutput = &workercore.ModelDeploymentForgerSandboxStateOutput{Enabled: true}
		f.Spec.Rollout.SLOGate = &workercore.ModelDeploymentForgerSLOGateSpec{
			MaxReopenAttempts:   ptr.To[int32](1),
			ReopenWindowSeconds: 86400,
		}
	})

	cli := newForgerTestFakeClient(node0, nms0, md, mdf)
	ctx := context.Background()
	pinRoleParallelism := func() {
		var cur workercore.ModelDeployment
		require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(md), &cur))
		if len(cur.Status.Roles) == 0 {
			cur.Status.Roles = []workercore.ModelDeploymentRoleStatus{{Name: "decode"}}
		}
		cur.Status.Roles[0].Parallelism = *roleParallelism.DeepCopy()
		require.NoError(t, cli.Status().Update(ctx, &cur))
	}

	admitServingPods := func() {
		var curMD workercore.ModelDeployment
		require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(md), &curMD))
		var podList core.PodList
		require.NoError(t, cli.List(
			ctx, &podList,
			ctrlcli.InNamespace(md.Namespace),
			ctrlcli.MatchingLabels{modelDeploymentLabelKeyName: modelDeploymentLabelValueName},
		))
		for i := range podList.Items {
			p := podList.Items[i].DeepCopy()
			if p.DeletionTimestamp != nil {
				continue
			}
			ord, ok := modelDeploymentPodOrdinal(p)
			if !ok {
				continue
			}
			if !podIsReady(p) {
				markServingPodReadyEligible(t, cli, p, "node-0", sentinel.Host, sentinel.Port)
			}
			wl := admit(composeReplicaGroup(&curMD, "decode", ord, []*core.Pod{p}))
			var existingWL kueue.Workload
			if err := cli.Get(ctx, ctrlcli.ObjectKeyFromObject(wl), &existingWL); kerrors.IsNotFound(err) {
				require.NoError(t, cli.Create(ctx, wl))
			} else if err == nil {
				wl.ResourceVersion = existingWL.ResourceVersion
				wl.UID = existingWL.UID
				_ = cli.Update(ctx, wl)
				_ = cli.Status().Update(ctx, wl)
			}
		}
	}

	mdRec := &ModelDeploymentReconciler{
		Client:    cli,
		APIReader: cli,
	}
	_, err := mdRec.Reconcile(ctx, ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(md)})
	require.NoError(t, err)
	admitServingPods()
	_, err = mdRec.Reconcile(ctx, ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(md)})
	require.NoError(t, err)
	pinRoleParallelism()

	ing := &recordingIngestClient{}
	ing.answer(modelstore.IngestKindForgeState, forgeStateAnswer(stateDigest1, ""), nil)
	ing.answer(modelstore.IngestKindKernel, &modelstore.IngestTreeResponse{
		ManifestDigest:         mkaDigest1,
		DispatchManifestDigest: dispDigest1,
		SizeBytes:              4096,
		FileCount:              3,
		SeedNode:               "node-0",
		KernelKeys:             []string{key1},
	}, nil)

	goodputCli := &staticGoodputClient{
		resp: &runtimecontrol.GoodputWindowResponse{
			BootID:                                "boot-leader-1",
			WindowSeconds:                         60,
			TotalCompleted:                        40,
			NGood:                                 38,
			GoodputRequestsPerSecond:              0.8,
			GoodputGenerationTokensPerSecond:      80.0,
			GoodputGenerationTokensPerSecondCILow: 75.0,
			TTFTMilliseconds:                      210.0,
			TTFTMillisecondsCIHigh:                240.0,
			ITLMilliseconds:                       22.0,
			ITLMillisecondsCIHigh:                 28.0,
			ErrorRate:                             0.0,
			ErrorCIHigh:                           0.01,
		},
	}

	r := newForgeStateReconciler(cli, ing, curNow)
	r.Now = func() time.Time { return curNow }
	r.GoodputClient = goodputCli
	req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}

	// Generation 1: Finalizer -> Probing (window 1 defers explicit SLO until 2 consecutive deficit windows) -> cooldown -> Probing (window 2) -> Forging.
	for range 3 {
		_, err = r.Reconcile(ctx, req)
		require.NoError(t, err)
	}
	curNow = curNow.Add(effectiveProbeCooldown(mdf) + time.Second)
	for range 2 {
		_, err = r.Reconcile(ctx, req)
		require.NoError(t, err)
	}

	var liveMDF workercore.ModelDeploymentForger
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	rs := findForgerRoleStatus(&liveMDF, "decode")
	require.NotNil(t, rs)
	require.NotNil(t, rs.ActiveSandbox)

	// Verify Generation 1 forge-request.json includes Topology (preserving nil vs explicit 0), SLO, TrafficSnapshot, EngineImage, and excluded no-production-hook op!
	var gen1CM core.ConfigMap
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKey{Namespace: md.Namespace, Name: rs.ActiveSandbox.ConfigMapName}, &gen1CM))
	var freq1 modelforger.ForgeRequest
	require.NoError(t, json.Unmarshal([]byte(gen1CM.Data[modelforger.ForgeRequestFileName]), &freq1))
	assert.Equal(t, []string{key1}, freq1.TargetKernelKeys, "no-production-hook bottleneck must be excluded in Active mode")
	require.NotNil(t, freq1.Topology)
	require.NotNil(t, freq1.Topology.Parallelism.Declared.TensorParallel)
	assert.Equal(t, int32(4), *freq1.Topology.Parallelism.Declared.TensorParallel)
	require.NotNil(t, freq1.Topology.Parallelism.Declared.DataParallelLocal)
	assert.Equal(t, int32(0), *freq1.Topology.Parallelism.Declared.DataParallelLocal)
	assert.Nil(t, freq1.Topology.Parallelism.Declared.PipelineParallel, "unset parallelism pointers must stay nil")
	require.NotNil(t, freq1.SLO)
	origFP := freq1.SLO.SLOFingerprint
	assert.NotEmpty(t, origFP)
	require.NotNil(t, freq1.TrafficSnapshot)
	assert.Equal(t, md.Spec.Roles[0].Image, freq1.EngineImage)

	// Complete Generation 1 sandbox -> publish state artifact (with worker.gpustack.ai/forger-state-attestation) + MKA.
	var sbPod core.Pod
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKey{Namespace: md.Namespace, Name: rs.ActiveSandbox.PodName}, &sbPod))
	sbPod.Spec.NodeName = "node-0"
	require.NoError(t, cli.Update(ctx, &sbPod))
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(&sbPod), &sbPod))
	sbPod.Status.Phase = core.PodRunning
	sbPod.Status.InitContainerStatuses = []core.ContainerStatus{
		{Name: modelforger.RunnerContainerName, State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 0}}},
		{Name: modelforger.VerifierContainerName, State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 0}}},
	}
	require.NoError(t, cli.Status().Update(ctx, &sbPod))

	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)

	// Verify mdfsa carries canonical previousStateAttestation annotation and mark mdfsa + MKA Resolved!
	var sa1 workercore.ModelDeploymentForgerStateArtifact
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKey{Namespace: md.Namespace, Name: "qwen-decode-forger-decode-state-gen-1"}, &sa1))
	assert.NotEmpty(t, sa1.Annotations[workercore.ModelDeploymentForgerStateAttestationAnnotationKey])
	sa1.Status.Resolved = &workercore.ModelArtifactResolved{ManifestDigest: stateDigest1, ResolvedTime: meta.NewTime(curNow)}
	ModelDeploymentForgerStateArtifactConditionResolved.True(&sa1, workercore.ModelDeploymentForgerStateArtifactReasonResolved, "ready")
	ModelDeploymentForgerStateArtifactConditionPinned.True(&sa1, workercore.ModelDeploymentForgerStateArtifactReasonPinned, "pinned")
	require.NoError(t, cli.Status().Update(ctx, &sa1))

	var mka1 workercore.ModelKernelArtifact
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKey{Namespace: md.Namespace, Name: "qwen-decode-forger-decode-gen-1"}, &mka1))
	mka1.Status.Resolved = &workercore.ModelKernelArtifactResolved{
		ManifestDigest:         mkaDigest1,
		DispatchManifestDigest: dispDigest1,
		ResolvedTime:           meta.NewTime(curNow),
		DigestSource:           workercore.ModelKernelArtifactDigestSourceForge,
	}
	mka1.Status.Nodes = &workercore.ModelArtifactNodes{Ready: 1}
	ModelKernelArtifactConditionResolved.True(&mka1, workercore.ModelKernelArtifactReasonResolved, "ready")
	ModelKernelArtifactConditionPinned.True(&mka1, workercore.ModelKernelArtifactReasonPinned, "pinned")
	require.NoError(t, cli.Status().Update(ctx, &mka1))

	// Advance Publishing -> Promoting (writes active forger-window on MD!).
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)

	var midMD workercore.ModelDeployment
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(md), &midMD))
	assert.NotEmpty(t, midMD.Annotations[workercore.ModelDeploymentForgerWindowAnnotationKey],
		"Promoting phase must publish TTL-bounded forger-window annotation")

	// Mark MKA converged on serving pod & ModelDeployment status so Promoting settles as Promoted!
	sentinel.mu.Lock()
	sentinel.DefaultDispatchDigest = dispDigest1
	sentinel.DefaultLoadedKeys = []string{key1}
	sentinel.mu.Unlock()
	for range 6 {
		_, err = mdRec.Reconcile(ctx, ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(&midMD)})
		require.NoError(t, err)
		admitServingPods()
	}
	pinRoleParallelism()

	curNow = curNow.Add(5 * time.Second)
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)

	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	rs = findForgerRoleStatus(&liveMDF, "decode")
	require.NotNil(t, rs)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
	require.NotNil(t, rs.SLOState)
	assert.Equal(t, origFP, rs.SLOState.SLOFingerprint)
	require.NotNil(t, rs.SLOState.PromotedGoodputBaseline)
	require.NotNil(t, rs.SLOState.PromotedGoodputBaseline.GoodputRequestsPerSecond)
	assert.InDelta(t, 0.8, rs.SLOState.PromotedGoodputBaseline.GoodputRequestsPerSecond.AsApproximateFloat64(), 1e-6)
	require.NotNil(t, rs.SLOState.PromotedGoodputBaseline.GoodputGenerationTokensPerSecond)
	assert.InDelta(t, 80.0, rs.SLOState.PromotedGoodputBaseline.GoodputGenerationTokensPerSecond.AsApproximateFloat64(), 1e-6)
	require.NotNil(t, rs.SLOState.PromotedGoodputBaseline.TTFTMilliseconds)
	assert.InDelta(t, 210.0, rs.SLOState.PromotedGoodputBaseline.TTFTMilliseconds.AsApproximateFloat64(), 1e-6)
	require.NotNil(t, rs.SLOState.PromotedGoodputBaseline.ITLMilliseconds)
	assert.InDelta(t, 22.0, rs.SLOState.PromotedGoodputBaseline.ITLMilliseconds.AsApproximateFloat64(), 1e-6)
	require.NotNil(t, rs.SLOState.PromotedGoodputBaseline.ErrorRate)
	assert.Equal(t, "0.95", rs.SLOState.PromotedGoodputBaseline.LatencyQuantile)

	// Volatile baseline jitter (Goodput changes 80 -> 72 tok/s) MUST NOT change sloFingerprint or bypass cooldown!
	goodputCli.resp.GoodputGenerationTokensPerSecond = 72.0
	curNow = curNow.Add(30 * time.Second) // < 600s cooldown
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, findForgerRoleStatus(&liveMDF, "decode").Phase,
		"volatile baseline jitter must not defeat probe cooldown")

	// Tightening explicit SLO target (100 -> 140 tok/s) changes sloFingerprint, bypasses cooldown, reopens covered key1, and injects previousStateAttestation!
	liveMDF.Spec.Roles[0].SLO.TargetGenerationTokensPerSecond = ptr.To(resource.MustParse("140"))
	liveMDF.Generation++
	require.NoError(t, cli.Update(ctx, &liveMDF))

	for range 2 {
		_, err = r.Reconcile(ctx, req)
		require.NoError(t, err)
	}

	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	rs = findForgerRoleStatus(&liveMDF, "decode")
	require.NotNil(t, rs)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseForging, rs.Phase)
	assert.Equal(t, int32(1), rs.SLOState.ReopenAttempts)
	require.NotNil(t, rs.ActiveSandbox)

	var gen2CM core.ConfigMap
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKey{Namespace: md.Namespace, Name: rs.ActiveSandbox.ConfigMapName}, &gen2CM))
	var freq2 modelforger.ForgeRequest
	require.NoError(t, json.Unmarshal([]byte(gen2CM.Data[modelforger.ForgeRequestFileName]), &freq2))
	require.NotNil(t, freq2.PreviousStateAttestation, "reopened generation must receive operator-verified previousStateAttestation")
	assert.Equal(t, stateDigest1, freq2.PreviousStateAttestation.ManifestDigest)
	assert.Equal(t, modelforger.VerifiedExecutionModeBrokeredIsolatedWorker, freq2.PreviousStateAttestation.VerifiedExecutionMode)
	assert.Equal(t, origFP, freq2.PreviousStateAttestation.SLOFingerprint)

	// Finish Gen 2 with runner exit 1 (no faster kernel), then tighten SLO again:
	// 1) With maxReopenAttempts=1 already consumed -> Skipped with ReopenBudgetExhausted!
	var sb2 core.Pod
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKey{Namespace: md.Namespace, Name: rs.ActiveSandbox.PodName}, &sb2))
	sb2.Spec.NodeName = "node-0"
	require.NoError(t, cli.Update(ctx, &sb2))
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKeyFromObject(&sb2), &sb2))
	sb2.Status.InitContainerStatuses = []core.ContainerStatus{{
		Name:  modelforger.RunnerContainerName,
		State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 1, Message: "no candidate beat incumbent"}},
	}}
	require.NoError(t, cli.Status().Update(ctx, &sb2))
	_, err = r.Reconcile(ctx, req)
	require.NoError(t, err)

	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	liveMDF.Spec.Roles[0].SLO.TargetGenerationTokensPerSecond = ptr.To(resource.MustParse("160"))
	liveMDF.Generation++
	require.NoError(t, cli.Update(ctx, &liveMDF))

	for range 2 {
		_, err = r.Reconcile(ctx, req)
		require.NoError(t, err)
	}
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	rs = findForgerRoleStatus(&liveMDF, "decode")
	require.NotNil(t, rs)
	assert.Equal(t, workercore.ModelDeploymentForgerReasonReopenBudgetExhausted, rs.Generations[len(rs.Generations)-1].Reason)

	// 2) Raise maxReopenAttempts to 3, but shrink non_overlapped_share_interval to [0.02, 0.08] under saturation:
	// max speedup 1/(1-0.08) = 1.087x < 200/72 = 2.77x -> Skipped with SLOGapUnreachableByKernel!
	sentinel.mu.Lock()
	sentinel.ProbePayload.WindowMetrics.NonOverlappedShareInterval = []float64{0.02, 0.08}
	sentinel.mu.Unlock()
	liveMDF.Spec.Rollout.SLOGate.MaxReopenAttempts = ptr.To[int32](3)
	liveMDF.Spec.Roles[0].SLO.TargetGenerationTokensPerSecond = ptr.To(resource.MustParse("200"))
	liveMDF.Generation++
	require.NoError(t, cli.Update(ctx, &liveMDF))

	for range 2 {
		_, err = r.Reconcile(ctx, req)
		require.NoError(t, err)
	}
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	rs = findForgerRoleStatus(&liveMDF, "decode")
	require.NotNil(t, rs)
	assert.Equal(t, workercore.ModelDeploymentForgerReasonSLOGapUnreachableByKernel, rs.Generations[len(rs.Generations)-1].Reason)
}

func TestModelDeploymentForgerRound1ReviewRegressions(t *testing.T) {
	now := time.Date(2026, 12, 3, 6, 0, 0, 0, time.UTC)

	// 1. maxErrorRate-only role SLO sets hasTarget=true and evaluates ErrorCIHigh.
	maxErr := 0.01
	sloOnlyErr := &modelforger.ForgeSLOContext{
		Source:        "forger_role_override",
		Scope:         string(workercore.ModelDeploymentForgerSLOScopeRole),
		WindowSeconds: 60,
		Metric:        string(workercore.ModelDeploymentForgerSLOMetricGoodput),
		MaxErrorRate:  &maxErr,
	}
	hasTarget, met, _ := goodputWindowMeetsExplicitSLO(sloOnlyErr, &runtimecontrol.GoodputWindowResponse{
		TotalCompleted:      100,
		ErrorOrTimeoutCount: 2,
		ErrorRate:           0.02,
		ErrorCIHigh:         0.05,
	})
	assert.True(t, hasTarget)
	assert.False(t, met)

	// 2. Role-scoped SLO ignores horizontal Replicas-only change, while Deployment-scoped triggers.
	topo2 := &modelforger.ForgeTopologyContext{
		RoleName: "decode",
		Replicas: 2,
		Parallelism: workercore.ModelDeploymentRoleParallelismStatus{
			LoadBalance: workercore.ModelDeploymentLoadBalanceInternal,
			Source:      workercore.ModelDeploymentParallelismSourceStatus{Kind: workercore.ModelDeploymentParallelismSourceKindUnknown, Complete: true},
		},
	}
	fp2, err := modelforger.ComputeStableSLOFingerprint(sloOnlyErr, topo2)
	require.NoError(t, err)
	topo5 := *topo2
	topo5.Replicas = 5
	slo5 := *sloOnlyErr
	fp5, err := modelforger.ComputeStableSLOFingerprint(&slo5, &topo5)
	require.NoError(t, err)
	slo5.SLOFingerprint = fp5
	assert.False(t, sloContractChangedIgnoringRoleReplicas(&slo5, &topo5, fp2))

	depSLO := *sloOnlyErr
	depSLO.Scope = string(workercore.ModelDeploymentForgerSLOScopeDeployment)
	fpDep2, err := modelforger.ComputeStableSLOFingerprint(&depSLO, topo2)
	require.NoError(t, err)
	fpDep5, err := modelforger.ComputeStableSLOFingerprint(&depSLO, &topo5)
	require.NoError(t, err)
	depSLO.SLOFingerprint = fpDep5
	assert.True(t, sloContractChangedIgnoringRoleReplicas(&depSLO, &topo5, fpDep2))

	// 3. ModelArtifact with Nodes == nil or Ready == 0 (Downloading == 0) holds with KnowledgePackNotReady.
	zeroReadyMA := &workercore.ModelArtifact{
		ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "zero-ready-kb", UID: "uid-zero"},
		Spec: workercore.ModelArtifactSpec{
			Source: workercore.ModelArtifactSource{
				HuggingFace: &workercore.ModelArtifactHubSource{Repository: "org/kb"},
			},
		},
		Status: workercore.ModelArtifactStatus{
			Resolved: &workercore.ModelArtifactResolved{ManifestDigest: "sha256:" + strings.Repeat("9", 64)},
			Nodes:    &workercore.ModelArtifactNodes{Ready: 0, Downloading: 0, Failed: 0},
		},
	}
	ModelArtifactConditionResolved.True(zeroReadyMA, "Resolved", "resolved")
	md := newForgerTestDeployment()
	mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
		f.Spec.Sandbox.KnowledgePacks = []workercore.ModelDeploymentForgerKnowledgePack{{
			Name:   "pack-zero",
			Source: workercore.ModelDeploymentForgerKnowledgePackSource{ArtifactRef: &workercore.ModelDeploymentForgerKnowledgePackArtifactRef{Name: zeroReadyMA.Name}},
		}}
	})
	cli := newForgerTestFakeClient(zeroReadyMA, md, mdf)
	rec := newForgeStateReconciler(cli, &recordingIngestClient{}, now)
	res, err := rec.resolveForgerKnowledgePacks(context.Background(), mdf, &md.Spec.Roles[0], modelkernelkey.NodeHardware{Manufacturer: "nvidia", Arch: "sm_90a"})
	require.NoError(t, err)
	assert.Equal(t, workercore.ModelDeploymentForgerReasonKnowledgePackNotReady, res.HoldReason)

	// 4. syncTargetForgerWindow write path preserves unexpired window owned by another Forger UID.
	foreignWin, err := json.Marshal(workercore.ModelDeploymentForgerWindow{
		Role:      "decode",
		Phase:     string(workercore.ModelDeploymentForgerRolePhaseProbing),
		OwnerUID:  "foreign-forger-uid",
		Term:      1,
		StartedAt: meta.NewTime(now),
		ExpiresAt: meta.NewTime(now.Add(60 * time.Second)),
	})
	require.NoError(t, err)
	var liveMD workercore.ModelDeployment
	require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(md), &liveMD))
	liveMD.Annotations = map[string]string{
		workercore.ModelDeploymentForgerWindowAnnotationKey: string(foreignWin),
	}
	require.NoError(t, cli.Update(context.Background(), &liveMD))

	mdf.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
		Name:  "decode",
		Phase: workercore.ModelDeploymentForgerRolePhaseProbing,
	}}
	require.NoError(t, rec.syncTargetForgerWindow(context.Background(), mdf, &liveMD, now))
	require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(md), &liveMD))
	winAfter, ok := readForgerWindow(&liveMD)
	require.True(t, ok)
	assert.Equal(t, "foreign-forger-uid", winAfter.OwnerUID)
}

func TestRuntimeEnvironmentFromRuntimeConfig(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		rc      *runtimecontrol.RuntimeConfigState
		want    *modelforger.RuntimeEnvironment
		wantErr bool
	}{
		{
			name: "nil state omits runtimeEnvironment",
			rc:   nil,
			want: nil,
		},
		{
			name: "older sentinel without runtime_environment omits gracefully",
			rc: &runtimecontrol.RuntimeConfigState{
				Values: map[string]any{"some_other_key": "1"},
			},
			want: nil,
		},
		{
			name: "parses snake_case CUDA fields from Values",
			rc: &runtimecontrol.RuntimeConfigState{
				Values: map[string]any{
					"runtime_environment": map[string]any{
						"libc_ver":             "2.39",
						"cuda_driver_version":  "570.124",
						"cuda_runtime_version": "12.9",
						"ptxas_max_isa":        "sm_90a",
					},
				},
			},
			want: &modelforger.RuntimeEnvironment{
				LibcVer:            "2.39",
				CUDADriverVersion:  "570.124",
				CUDARuntimeVersion: "12.9",
				PtxasMaxISA:        "sm_90a",
			},
		},
		{
			name: "parses camelCase ROCm fields from rank Values",
			rc: &runtimecontrol.RuntimeConfigState{
				Ranks: []runtimecontrol.RankReceipt{
					{
						RankID: 0,
						Values: map[string]any{
							"runtimeEnvironment": map[string]any{
								"libcVer":           "2.35",
								"hipRuntimeVersion": "6.3.42131",
							},
						},
					},
				},
			},
			want: &modelforger.RuntimeEnvironment{
				LibcVer:           "2.35",
				HIPRuntimeVersion: "6.3.42131",
			},
		},
		{
			name: "drops invalid control-char values gracefully",
			rc: &runtimecontrol.RuntimeConfigState{
				Values: map[string]any{
					"runtime_environment": map[string]any{
						"cuda_driver_version": "570\n124",
					},
				},
			},
			want:    nil,
			wantErr: true,
		},
		{
			name: "prefers top-level typed RuntimeEnvironment over Values fallback",
			rc: &runtimecontrol.RuntimeConfigState{
				RuntimeEnvironment: &runtimecontrol.RuntimeEnvironment{
					LibcVer:            "2.39",
					CUDADriverVersion:  "575.51",
					CUDARuntimeVersion: "12.9",
					PtxasMaxISA:        "sm_90a",
				},
				Values: map[string]any{
					"runtime_environment": map[string]any{
						"libc_ver":            "2.31",
						"cuda_driver_version": "550.00",
					},
				},
			},
			want: &modelforger.RuntimeEnvironment{
				LibcVer:            "2.39",
				CUDADriverVersion:  "575.51",
				CUDARuntimeVersion: "12.9",
				PtxasMaxISA:        "sm_90a",
			},
		},
		{
			name: "reads typed RankReceipt RuntimeEnvironment before map fallback",
			rc: &runtimecontrol.RuntimeConfigState{
				Ranks: []runtimecontrol.RankReceipt{
					{
						RankID: 0,
						RuntimeEnvironment: &runtimecontrol.RuntimeEnvironment{
							LibcVer:           "2.35",
							HIPRuntimeVersion: "6.4.0",
						},
					},
				},
			},
			want: &modelforger.RuntimeEnvironment{
				LibcVer:           "2.35",
				HIPRuntimeVersion: "6.4.0",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, err := runtimeEnvironmentFromRuntimeConfigWithErr(tc.rc)
			if tc.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestExtractArtifactFormatDispatchTelemetry(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		rc   *runtimecontrol.RuntimeConfigState
		want []workercore.ModelDeploymentForgerArtifactFormatDispatch
	}{
		{
			name: "older sentinel without per-format telemetry returns nil",
			rc:   &runtimecontrol.RuntimeConfigState{Values: map[string]any{}},
			want: nil,
		},
		{
			name: "aggregates device_aot and python_source deterministically sorted",
			rc: &runtimecontrol.RuntimeConfigState{
				Values: map[string]any{
					"kernel_dispatch_by_format": map[string]any{
						"python_source": map[string]any{
							"applicable_invocations": float64(50),
							"eager_hits":             float64(10),
							"compiled_hits":          float64(20),
							"graph_bound_replays":    float64(15),
							"shape_mismatches":       float64(2),
							"runtime_fallbacks":      float64(1),
						},
						"device_aot": map[string]any{
							"applicable_invocations": float64(100),
							"forged_executions":      float64(99),
							"shape_mismatches":       float64(1),
							"runtime_fallbacks":      float64(0),
						},
					},
				},
			},
			want: []workercore.ModelDeploymentForgerArtifactFormatDispatch{
				{
					ArtifactFormat:        "device_aot",
					ApplicableInvocations: 100,
					ForgedExecutions:      99,
					ShapeMismatches:       1,
					RuntimeFallbacks:      0,
				},
				{
					ArtifactFormat:        "python_source",
					ApplicableInvocations: 50,
					ForgedExecutions:      45,
					ShapeMismatches:       2,
					RuntimeFallbacks:      1,
				},
			},
		},
		{
			name: "prefers top-level typed KernelDispatchByFormat over Values fallback",
			rc: &runtimecontrol.RuntimeConfigState{
				KernelDispatchByFormat: map[string]runtimecontrol.KernelDispatchFormatStats{
					"device_aot": {
						ApplicableInvocations: 200,
						ForgedExecutions:      195,
						ShapeMismatches:       3,
						RuntimeFallbacks:      2,
					},
					"python_source": {
						ApplicableInvocations: 30,
						EagerHits:             5,
						CompiledHits:          10,
						GraphBoundReplays:     12,
						ShapeMismatches:       1,
						RuntimeFallbacks:      0,
					},
				},
				Values: map[string]any{
					"kernel_dispatch_by_format": map[string]any{
						"device_aot": map[string]any{
							"applicable_invocations": float64(1),
							"forged_executions":      float64(1),
						},
					},
				},
			},
			want: []workercore.ModelDeploymentForgerArtifactFormatDispatch{
				{
					ArtifactFormat:        "device_aot",
					ApplicableInvocations: 200,
					ForgedExecutions:      195,
					ShapeMismatches:       3,
					RuntimeFallbacks:      2,
				},
				{
					ArtifactFormat:        "python_source",
					ApplicableInvocations: 30,
					ForgedExecutions:      27,
					ShapeMismatches:       1,
					RuntimeFallbacks:      0,
				},
			},
		},
		{
			name: "aggregates typed RankReceipt KernelDispatchByFormat when top-level is empty",
			rc: &runtimecontrol.RuntimeConfigState{
				Ranks: []runtimecontrol.RankReceipt{
					{
						RankID: 0,
						KernelDispatchByFormat: map[string]runtimecontrol.KernelDispatchFormatStats{
							"device_aot": {
								ApplicableInvocations: 10,
								ForgedExecutions:      9,
								ShapeMismatches:       1,
							},
						},
					},
					{
						RankID: 1,
						KernelDispatchByFormat: map[string]runtimecontrol.KernelDispatchFormatStats{
							"device_aot": {
								ApplicableInvocations: 20,
								ForgedExecutions:      19,
								RuntimeFallbacks:      1,
							},
						},
					},
				},
			},
			want: []workercore.ModelDeploymentForgerArtifactFormatDispatch{
				{
					ArtifactFormat:        "device_aot",
					ApplicableInvocations: 30,
					ForgedExecutions:      28,
					ShapeMismatches:       1,
					RuntimeFallbacks:      1,
				},
			},
		},
		{
			name: "falls back to artifact_format_dispatch_stats when primary key has non-map entries",
			rc: &runtimecontrol.RuntimeConfigState{
				Values: map[string]any{
					"kernel_dispatch_by_format": map[string]any{
						"bad": "not-a-map",
					},
					"artifact_format_dispatch_stats": map[string]any{
						"device_aot": map[string]any{
							"applicable_invocations": float64(12),
							"forged_executions":      float64(11),
						},
					},
				},
			},
			want: []workercore.ModelDeploymentForgerArtifactFormatDispatch{
				{
					ArtifactFormat:        "device_aot",
					ApplicableInvocations: 12,
					ForgedExecutions:      11,
				},
			},
		},
		{
			name: "filters all-zero entries and collapses unknown formats into bounded canonical buckets",
			rc: &runtimecontrol.RuntimeConfigState{
				KernelDispatchByFormat: map[string]runtimecontrol.KernelDispatchFormatStats{
					"zero_fmt":      {ApplicableInvocations: 0, ForgedExecutions: 0},
					"device_aot":    {ApplicableInvocations: 120, ForgedExecutions: 110},
					"python_source": {ApplicableInvocations: 80, ForgedExecutions: 70},
					"fmt_a":         {ApplicableInvocations: 10, ForgedExecutions: 10},
					"fmt_b":         {ApplicableInvocations: 50, ForgedExecutions: 50},
					"fmt_c":         {ApplicableInvocations: 50, ForgedExecutions: 50},
					"fmt_d":         {ApplicableInvocations: 90, ForgedExecutions: 90},
					"fmt_e":         {ApplicableInvocations: 80, ForgedExecutions: 80},
					"fmt_f":         {ApplicableInvocations: 70, ForgedExecutions: 70},
					"fmt_g":         {ApplicableInvocations: 60, ForgedExecutions: 60},
					"fmt_h":         {ApplicableInvocations: 40, ForgedExecutions: 40},
					"fmt_i":         {ApplicableInvocations: 30, ForgedExecutions: 30},
					"fmt_low":       {ApplicableInvocations: 5, ForgedExecutions: 5},
				},
			},
			want: []workercore.ModelDeploymentForgerArtifactFormatDispatch{
				{ArtifactFormat: "other", ApplicableInvocations: 485, ForgedExecutions: 485},
				{ArtifactFormat: "device_aot", ApplicableInvocations: 120, ForgedExecutions: 110},
				{ArtifactFormat: "python_source", ApplicableInvocations: 80, ForgedExecutions: 70},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := extractArtifactFormatDispatchTelemetry(tc.rc)
			assert.LessOrEqual(t, len(got), 3)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestArtifactFormatDispatchDeltaNoDoubleCounting(t *testing.T) {
	beforeDeviceAOT := testutil.ToFloat64(ForgerKernelArtifactFormatDispatchHitsTotal.WithLabelValues(modelforger.ArtifactFormatDeviceAOT))
	beforeOther := testutil.ToFloat64(ForgerKernelArtifactFormatDispatchHitsTotal.WithLabelValues("other"))

	rs := &workercore.ModelDeploymentForgerRoleStatus{}
	first := []workercore.ModelDeploymentForgerArtifactFormatDispatch{
		{
			ArtifactFormat:        modelforger.ArtifactFormatDeviceAOT,
			ApplicableInvocations: 100,
			ForgedExecutions:      90,
		},
	}

	// First reconcile records initial 90 executions.
	delta1 := artifactFormatDispatchDelta(rs.KernelDispatchByFormat, first)
	rs.KernelDispatchByFormat = first
	recordForgerArtifactFormatDispatchMetrics(delta1)
	assert.Equal(t, beforeDeviceAOT+90, testutil.ToFloat64(ForgerKernelArtifactFormatDispatchHitsTotal.WithLabelValues(modelforger.ArtifactFormatDeviceAOT)))

	// Repeated reconcile with unchanged cumulative totals adds 0 delta.
	delta2 := artifactFormatDispatchDelta(rs.KernelDispatchByFormat, first)
	rs.KernelDispatchByFormat = first
	recordForgerArtifactFormatDispatchMetrics(delta2)
	assert.Empty(t, delta2)
	assert.Equal(t, beforeDeviceAOT+90, testutil.ToFloat64(ForgerKernelArtifactFormatDispatchHitsTotal.WithLabelValues(modelforger.ArtifactFormatDeviceAOT)))

	// Subsequent reconcile with +25 new executions adds exactly 25.
	second := []workercore.ModelDeploymentForgerArtifactFormatDispatch{
		{
			ArtifactFormat:        modelforger.ArtifactFormatDeviceAOT,
			ApplicableInvocations: 130,
			ForgedExecutions:      115,
		},
	}
	delta3 := artifactFormatDispatchDelta(rs.KernelDispatchByFormat, second)
	rs.KernelDispatchByFormat = second
	recordForgerArtifactFormatDispatchMetrics(delta3)
	assert.Equal(t, beforeDeviceAOT+115, testutil.ToFloat64(ForgerKernelArtifactFormatDispatchHitsTotal.WithLabelValues(modelforger.ArtifactFormatDeviceAOT)))

	// Counter reset below previous value yields 0 delta (never negative).
	reset := []workercore.ModelDeploymentForgerArtifactFormatDispatch{
		{
			ArtifactFormat:        modelforger.ArtifactFormatDeviceAOT,
			ApplicableInvocations: 10,
			ForgedExecutions:      8,
		},
	}
	delta4 := artifactFormatDispatchDelta(rs.KernelDispatchByFormat, reset)
	assert.Empty(t, delta4)
	recordForgerArtifactFormatDispatchMetrics(delta4)
	assert.Equal(t, beforeDeviceAOT+115, testutil.ToFloat64(ForgerKernelArtifactFormatDispatchHitsTotal.WithLabelValues(modelforger.ArtifactFormatDeviceAOT)))

	// Defense-in-depth: unknown format labels collapse into "other" and never double-count across arbitrary keys.
	recordForgerArtifactFormatDispatchMetrics([]workercore.ModelDeploymentForgerArtifactFormatDispatch{
		{ArtifactFormat: "untrusted_custom_format_a", ForgedExecutions: 12},
		{ArtifactFormat: "untrusted_custom_format_b", ForgedExecutions: 8},
	})
	assert.Equal(t, beforeOther+20, testutil.ToFloat64(ForgerKernelArtifactFormatDispatchHitsTotal.WithLabelValues("other")))
	assert.Equal(t, float64(0), testutil.ToFloat64(ForgerKernelArtifactFormatDispatchHitsTotal.WithLabelValues("untrusted_custom_format_a")))
}

func TestPromotingDispatchBaselineAdvancesOnlyOnConvergence(t *testing.T) {
	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)

	node0 := newForgerTestNode("node-0")
	mka := newNodeStoreKernelArtifact("qwen-decode-forger-decode-gen-1", "team-a", "3", "4", func(k *workercore.ModelKernelArtifact) {
		k.Spec.Compatibility.KernelKeys = []string{key1}
		k.Spec.Source.NodeStore.ForgerRef.Name = "qwen-decode-forger"
	})
	nms0 := &workercore.NodeModelStore{
		ObjectMeta: meta.ObjectMeta{Name: "node-0"},
		Spec:       workercore.NodeModelStoreSpec{PeerSyncEnabled: ptr.To(true)},
		Status: workercore.NodeModelStoreStatus{
			Models: []workercore.NodeModelStoreModel{{
				Digest: mka.Spec.Source.NodeStore.ManifestDigest,
				State:  workercore.NodeModelStoreModelStateReady,
			}},
		},
	}
	md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		d.Spec.Roles[0].Replicas = 1
		d.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: mka.Name}
	})
	initialBaseline := []workercore.ModelDeploymentForgerArtifactFormatDispatch{
		{
			ArtifactFormat:        modelforger.ArtifactFormatDeviceAOT,
			ApplicableInvocations: 10,
			ForgedExecutions:      10,
		},
	}
	mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
		f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
		f.Status.Binding = &workercore.ModelDeploymentForgerBindingStatus{
			TargetUID:  string(md.UID),
			TargetName: md.Name,
			Term:       1,
		}
		f.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
			Name:                   "decode",
			Phase:                  workercore.ModelDeploymentForgerRolePhasePromoting,
			ActiveGeneration:       1,
			ActiveKernelArtifact:   mka.Name,
			KernelDispatchByFormat: initialBaseline,
		}}
	})

	cli := newForgerTestFakeClient(node0, nms0, mka, md, mdf)
	sentinel := newMockSentinelServer(t, key1)
	sentinel.mu.Lock()
	sentinel.DefaultDispatchDigest = mka.Spec.Source.NodeStore.DispatchManifestDigest
	sentinel.DefaultLoadedKeys = []string{key1}
	sentinel.DefaultLoadError = ""
	sentinel.mu.Unlock()

	mdRec := &ModelDeploymentReconciler{
		Client:    cli,
		APIReader: cli,
		runtimeControlTarget: func(context.Context, *workercore.ModelDeployment, *workercore.ModelDeploymentRole, *core.Pod) (runtimecontrol.Target, error) {
			return runtimecontrol.Target{Scheme: "http", Host: sentinel.Host, Port: sentinel.Port}, nil
		},
	}
	mdReq := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(md)}
	_, err := mdRec.Reconcile(context.Background(), mdReq)
	require.NoError(t, err)
	var pods core.PodList
	require.NoError(t, cli.List(context.Background(), &pods, ctrlcli.InNamespace(md.Namespace)))
	require.Len(t, pods.Items, 1)
	p0 := pods.Items[0].DeepCopy()
	markServingPodReadyEligible(t, cli, p0, "node-0", sentinel.Host, sentinel.Port)
	require.NoError(t, cli.Create(context.Background(), admit(composeReplicaGroup(md, "decode", 0, []*core.Pod{p0}))))
	_, err = mdRec.Reconcile(context.Background(), mdReq)
	require.NoError(t, err)

	probe := &stubProbeClient{
		// Pass 1: sentinel has dispatch counters, but has not yet loaded the target dispatch digest -> not converged.
		runtimeConfigResp: &runtimecontrol.RuntimeConfigState{
			DispatchManifestDigest: "sha256:" + strings.Repeat("0", 64),
			LoadedKernelKeys:       []string{key1},
			KernelDispatchByFormat: map[string]runtimecontrol.KernelDispatchFormatStats{
				modelforger.ArtifactFormatDeviceAOT: {
					ApplicableInvocations: 60,
					ForgedExecutions:      55,
				},
			},
		},
	}
	r := &ModelDeploymentForgerReconciler{
		Client:      cli,
		APIReader:   cli,
		Recorder:    ctrlrecord.NewFakeRecorder(32),
		Now:         func() time.Time { return now },
		ProbeClient: probe,
		ResolveSentinelTarget: func(context.Context, *workercore.ModelDeployment, *workercore.ModelDeploymentRole, *core.Pod) (runtimecontrol.Target, error) {
			return runtimecontrol.Target{Scheme: "http", Host: sentinel.Host, Port: sentinel.Port}, nil
		},
	}
	mdfReq := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}
	beforeCounter := testutil.ToFloat64(ForgerKernelArtifactFormatDispatchHitsTotal.WithLabelValues(modelforger.ArtifactFormatDeviceAOT))

	// Pass 1 (non-converged): must NOT advance KernelDispatchByFormat or Prometheus counter.
	_, err = r.Reconcile(context.Background(), mdfReq)
	require.NoError(t, err)
	var gotPass1 workercore.ModelDeploymentForger
	require.NoError(t, cli.Get(context.Background(), mdfReq.NamespacedName, &gotPass1))
	rsPass1 := findForgerRoleStatus(&gotPass1, "decode")
	require.NotNil(t, rsPass1)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhasePromoting, rsPass1.Phase)
	assert.Equal(t, initialBaseline, rsPass1.KernelDispatchByFormat)
	assert.Equal(t, beforeCounter, testutil.ToFloat64(ForgerKernelArtifactFormatDispatchHitsTotal.WithLabelValues(modelforger.ArtifactFormatDeviceAOT)))

	// Pass 2 (converged): updates KernelDispatchByFormat to 95 and records full delta (+85 from baseline 10).
	probe.runtimeConfigResp = &runtimecontrol.RuntimeConfigState{
		DispatchManifestDigest: mka.Spec.Source.NodeStore.DispatchManifestDigest,
		LoadedKernelKeys:       []string{key1},
		KernelDispatchByFormat: map[string]runtimecontrol.KernelDispatchFormatStats{
			modelforger.ArtifactFormatDeviceAOT: {
				ApplicableInvocations: 100,
				ForgedExecutions:      95,
			},
		},
	}
	_, err = r.Reconcile(context.Background(), mdfReq)
	require.NoError(t, err)
	var gotPass2 workercore.ModelDeploymentForger
	require.NoError(t, cli.Get(context.Background(), mdfReq.NamespacedName, &gotPass2))
	rsPass2 := findForgerRoleStatus(&gotPass2, "decode")
	require.NotNil(t, rsPass2)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rsPass2.Phase)
	assert.Equal(t, []workercore.ModelDeploymentForgerArtifactFormatDispatch{
		{
			ArtifactFormat:        modelforger.ArtifactFormatDeviceAOT,
			ApplicableInvocations: 100,
			ForgedExecutions:      95,
		},
	}, rsPass2.KernelDispatchByFormat)
	assert.Equal(t, beforeCounter+85, testutil.ToFloat64(ForgerKernelArtifactFormatDispatchHitsTotal.WithLabelValues(modelforger.ArtifactFormatDeviceAOT)))

	// Pass 3 (converged after counter reset / empty dispatch stats): clears stale baseline.
	gotPass2.Status.Roles[0].Phase = workercore.ModelDeploymentForgerRolePhasePromoting
	require.NoError(t, cli.Status().Update(context.Background(), &gotPass2))
	probe.runtimeConfigResp = &runtimecontrol.RuntimeConfigState{
		DispatchManifestDigest: mka.Spec.Source.NodeStore.DispatchManifestDigest,
		LoadedKernelKeys:       []string{key1},
	}
	_, err = r.Reconcile(context.Background(), mdfReq)
	require.NoError(t, err)
	var gotPass3 workercore.ModelDeploymentForger
	require.NoError(t, cli.Get(context.Background(), mdfReq.NamespacedName, &gotPass3))
	rsPass3 := findForgerRoleStatus(&gotPass3, "decode")
	require.NotNil(t, rsPass3)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rsPass3.Phase)
	assert.Empty(t, rsPass3.KernelDispatchByFormat)
	assert.Equal(t, beforeCounter+85, testutil.ToFloat64(ForgerKernelArtifactFormatDispatchHitsTotal.WithLabelValues(modelforger.ArtifactFormatDeviceAOT)))
}

func TestModelDeploymentForger_EnginePluginBindingAndCaptureUnitsPassthrough(t *testing.T) {
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)

	node0 := newForgerTestNode("node-0")
	md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		d.Spec.Engine.Image = "vllm/vllm-openai:v0.8.5"
		d.Spec.Engine.Version = "0.8.5"
		d.Spec.Roles[0].Image = "vllm/vllm-openai:v0.8.5"
		d.Spec.Roles[0].EngineVersion = "0.8.5"
		d.Spec.Roles[0].Replicas = 1
	})
	mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
		f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
		f.Spec.Probe.MinActiveRequests = ptr.To[int32](0)
		f.Spec.Sandbox.RunnerMode = workercore.ModelDeploymentForgerRunnerModeExternal
		f.Spec.Sandbox.Runner = &workercore.ModelDeploymentForgerSandboxRunner{
			Image:           "registry.local/runner:v1.0.0",
			ImagePullPolicy: core.PullAlways,
		}
	})

	captureCaps := modelkernelkey.OpCapabilities{
		Manufacturer:      "nvidia",
		Arch:              "sm_90a",
		AllowCaptureUnits: true,
	}
	fxKeyObj, err := modelkernelkey.BuildWithCapabilities(modelkernelkey.BuildSpec{
		Engine:        "vllm",
		EngineVersion: "0.8.5",
		Manufacturer:  "nvidia",
		Arch:          "sm_90a",
		OpFamily:      modelkernelkey.OpFamilyFXSubgraph,
		ConstAxes:     map[string]int64{"hidden_size": 4096},
		InputDtypes:   []string{"bfloat16"},
		OutputDtypes:  []string{"bfloat16"},
	}, captureCaps)
	require.NoError(t, err)
	fxKey, err := modelkernelkey.FormatWithCapabilities(fxKeyObj, captureCaps)
	require.NoError(t, err)

	captureUnit := json.RawMessage(`{
		"schemaVersion": "gpustack-forge-capture/v1",
		"captureId": "cap_fx_01",
		"kind": "fx_subgraph",
		"localKernelKey": "` + fxKey + `",
		"engine": "vllm",
		"engineVersion": "0.8.5",
		"manufacturer": "nvidia",
		"architecture": "sm_90a",
		"irHash16": "0123456789abcdef",
		"nodes": [{"target": "aten.silu"}, {"target": "aten.mul"}]
	}`)

	payload := &runtimecontrol.ProbePayload{
		SchemaVersion: "flashinfer-trace/v1",
		Engine:        "vllm",
		EngineVersion: "0.8.5",
		Manufacturer:  "nvidia",
		Architecture:  "sm_90a",
		Bottlenecks: []runtimecontrol.ProbeBottleneck{{
			LocalKernelKey:      fxKey,
			OpFamily:            modelkernelkey.OpFamilyFXSubgraph,
			GPUTimeUs:           120.0,
			GPUTimeSharePercent: 45.0,
			CallCount:           4,
		}},
		CaptureUnits: []json.RawMessage{captureUnit},
		Diagnostics: runtimecontrol.ProbeDiagnostics{
			EnginePluginActive:          true,
			EnginePluginProtocolVersion: modelforger.ForgeEnginePluginProtocolVersion,
		},
	}

	leaderPod := &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Name:      "qwen-decode-0",
			Namespace: md.Namespace,
			Labels: map[string]string{
				modelDeploymentLabelKeyName:        modelDeploymentLabelValueName,
				modelDeploymentLabelKeyInstance:    md.Name,
				modelDeploymentLabelKeyComponent:   "decode",
				modelDeploymentReplicaOrdinalLabel: "0",
			},
		},
		Spec: core.PodSpec{NodeName: "node-0", Containers: []core.Container{{Name: modelDeploymentMainContainerName}}},
	}

	cli := newForgerTestFakeClient(node0, md, mdf, leaderPod)
	markServingPodReadyEligible(t, cli, leaderPod, "node-0", "10.0.0.10", 8000)

	r := &ModelDeploymentForgerReconciler{
		Client:        cli,
		APIReader:     cli,
		Recorder:      ctrlrecord.NewFakeRecorder(32),
		Now:           func() time.Time { return now },
		OperatorImage: "gpustack/gpustack-operator:test",
		ProbeClient: &stubProbeClient{
			readyResp: &runtimecontrol.ReadyResponse{Ready: true, BootID: "b1"},
			startResp: &runtimecontrol.ProbeResponse{State: runtimecontrol.ProbeStateCompleted, BootID: "b1", Payload: payload},
		},
	}
	req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}
	_, err = r.Reconcile(context.Background(), req)
	require.NoError(t, err)

	// Verify target ModelDeployment forger-binding annotation carries EnginePluginImage and PullPolicy.
	var boundMD workercore.ModelDeployment
	require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(md), &boundMD))
	binding, hasBinding, err := readForgerBinding(&boundMD)
	require.NoError(t, err)
	require.True(t, hasBinding)
	assert.Equal(t, "registry.local/runner:v1.0.0", binding.EnginePluginImage)
	assert.Equal(t, core.PullAlways, binding.EnginePluginImagePullPolicy)

	// Verify ForgeSandbox Pod mounts stage-engine-plugin initContainer and input ConfigMap carries captureUnits.
	var liveMDF workercore.ModelDeploymentForger
	require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &liveMDF))
	rs := findForgerRoleStatus(&liveMDF, "decode")
	require.NotNil(t, rs)
	require.NotNil(t, rs.ActiveSandbox)

	var sbPod core.Pod
	require.NoError(t, cli.Get(context.Background(), types.NamespacedName{Namespace: md.Namespace, Name: rs.ActiveSandbox.PodName}, &sbPod))
	assert.True(t, slices.ContainsFunc(sbPod.Spec.InitContainers, func(c core.Container) bool {
		return c.Name == modelforger.StageEnginePluginContainerName && c.Image == "registry.local/runner:v1.0.0"
	}))

	var inputCMName string
	for _, v := range sbPod.Spec.Volumes {
		if v.Name == modelforger.InputVolumeName && v.ConfigMap != nil {
			inputCMName = v.ConfigMap.Name
			break
		}
	}
	require.NotEmpty(t, inputCMName)
	var inputCM core.ConfigMap
	require.NoError(t, cli.Get(context.Background(), types.NamespacedName{Namespace: md.Namespace, Name: inputCMName}, &inputCM))
	require.Contains(t, inputCM.Data, "cu-cap_fx_01.json")
	var forgeReq modelforger.ForgeRequest
	require.NoError(t, json.Unmarshal([]byte(inputCM.Data[modelforger.ForgeRequestFileName]), &forgeReq))
	require.Equal(t, []string{fxKey}, forgeReq.TargetKernelKeys)
	require.NotNil(t, sbPod.Spec.ActiveDeadlineSeconds)
	require.Equal(t, modelforger.DeriveRunnerWallTimeBudgetSeconds(*sbPod.Spec.ActiveDeadlineSeconds), forgeReq.WallTimeBudgetSeconds)
	require.Len(t, forgeReq.CaptureUnits, 1)
	require.JSONEq(t, string(captureUnit), string(forgeReq.CaptureUnits[0]))

	// Updating runner image on mdf refreshes EnginePluginImage in forger-binding.
	liveMDF.Spec.Sandbox.Runner.Image = "registry.local/runner:v2.0.0"
	require.NoError(t, cli.Update(context.Background(), &liveMDF))
	_, err = r.Reconcile(context.Background(), req)
	require.NoError(t, err)
	require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(md), &boundMD))
	binding2, hasBinding2, err := readForgerBinding(&boundMD)
	require.NoError(t, err)
	require.True(t, hasBinding2)
	assert.Equal(t, "registry.local/runner:v2.0.0", binding2.EnginePluginImage)

	// Disabling ForgerEnableEnginePlugin gates capture-unit selection and omits CaptureUnits from sandboxes.
	settingtest.MergeDelegatedSettings(t, map[string]string{
		settings.ForgerEnableEnginePlugin.Name(): "false",
	})
	mdDisabled := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		d.Name = "qwen-md-disabled"
		d.Spec.Engine.Image = "vllm/vllm-openai:v0.8.5"
		d.Spec.Engine.Version = "0.8.5"
		d.Spec.Roles[0].Image = "vllm/vllm-openai:v0.8.5"
		d.Spec.Roles[0].EngineVersion = "0.8.5"
		d.Spec.Roles[0].Replicas = 1
	})
	mdfDisabled := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
		f.Name = "qwen-forger-disabled"
		f.Spec.TargetRef.Name = mdDisabled.Name
		f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
		f.Spec.Probe.MinActiveRequests = ptr.To[int32](0)
		f.Spec.Sandbox.RunnerMode = workercore.ModelDeploymentForgerRunnerModeExternal
		f.Spec.Sandbox.Runner = &workercore.ModelDeploymentForgerSandboxRunner{
			Image:           "registry.local/runner:v1.0.0",
			ImagePullPolicy: core.PullAlways,
		}
	})
	podDisabled := &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Name:      "qwen-disabled-0",
			Namespace: mdDisabled.Namespace,
			Labels: map[string]string{
				modelDeploymentLabelKeyName:        modelDeploymentLabelValueName,
				modelDeploymentLabelKeyInstance:    mdDisabled.Name,
				modelDeploymentLabelKeyComponent:   "decode",
				modelDeploymentReplicaOrdinalLabel: "0",
			},
		},
		Spec: core.PodSpec{NodeName: "node-0", Containers: []core.Container{{Name: modelDeploymentMainContainerName}}},
	}
	cliDisabled := newForgerTestFakeClient(node0, mdDisabled, mdfDisabled, podDisabled)
	markServingPodReadyEligible(t, cliDisabled, podDisabled, "node-0", "10.0.0.11", 8000)
	rDisabled := &ModelDeploymentForgerReconciler{
		Client:        cliDisabled,
		APIReader:     cliDisabled,
		Recorder:      ctrlrecord.NewFakeRecorder(32),
		Now:           func() time.Time { return now },
		OperatorImage: "gpustack/gpustack-operator:test",
		ProbeClient: &stubProbeClient{
			readyResp: &runtimecontrol.ReadyResponse{Ready: true, BootID: "b2"},
			startResp: &runtimecontrol.ProbeResponse{State: runtimecontrol.ProbeStateCompleted, BootID: "b2", Payload: payload},
		},
	}
	_, err = rDisabled.Reconcile(context.Background(), ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdfDisabled)})
	require.NoError(t, err)
	var liveDisabled workercore.ModelDeploymentForger
	require.NoError(t, cliDisabled.Get(context.Background(), ctrlcli.ObjectKeyFromObject(mdfDisabled), &liveDisabled))
	rsDisabled := findForgerRoleStatus(&liveDisabled, "decode")
	require.NotNil(t, rsDisabled)
	assert.Nil(t, rsDisabled.ActiveSandbox)
	assert.Empty(t, rsDisabled.ObservedBottlenecks)
}

func TestBuildSandboxModelProfileAndBucketBaselineLatencies(t *testing.T) {
	t.Parallel()

	key := "vllm/0.34/nvidia/sm_89/rmsnorm/0123456789abcdef"
	otherKey := "vllm/0.34/nvidia/sm_89/layernorm/fedcba9876543210"
	payload := &runtimecontrol.ProbePayload{
		Definitions: []runtimecontrol.ProbeDefinition{
			{Name: "rmsnorm_def", LocalKernelKey: key},
		},
		Workloads: []runtimecontrol.ProbeWorkload{
			// Definition-linked workload (empty LocalKernelKey) resolves via payload.Definitions.
			{
				UUID:               "wl-def-linked",
				Definition:         "rmsnorm_def",
				Axes:               map[string]int64{"num_tokens": 128},
				ObservedDurationUs: 12.8,
				CallCount:          4,
			},
			// Synthetic coverage workload (ObservedDurationUs == 0) is skipped from Kineto latencies.
			{
				UUID:               "wl-coverage",
				LocalKernelKey:     key,
				Axes:               map[string]int64{"num_tokens": 512},
				ObservedDurationUs: 0,
				CallCount:          0,
			},
		},
		WindowMetrics: &runtimecontrol.ProbeWindowMetrics{
			StageBucketRows: []runtimecontrol.ProbeStageBucketRow{
				// Row with Axes uses CanonicalBucketKey instead of synthetic BucketID.
				{
					LocalKernelKey: key,
					BucketID:       "wl-synthetic-id",
					Axes:           map[string]int64{"num_tokens": 1},
					StockLatencyUs: 1.9,
				},
				// Oversized BucketID without Axes is filtered out safely instead of failing BuildInputConfigMap.
				{
					LocalKernelKey: key,
					BucketID:       strings.Repeat("x", modelforger.MaxBucketKeyLength+10),
					StockLatencyUs: 5.0,
				},
				// Unselected key is ignored.
				{
					LocalKernelKey: otherKey,
					BucketID:       "num_tokens=1",
					StockLatencyUs: 9.0,
				},
			},
		},
		ModelProfile: &runtimecontrol.ProbeModelProfile{
			ModelClass: "Qwen3MoeForCausalLM",
			IsMoE:      true,
			NumLayers:  48,
			NumExperts: 128,
			TopK:       8,
			Quantization: &runtimecontrol.ProbeModelQuantization{
				Method:          "fp8",
				WeightDtype:     "float8_e4m3fn",
				WeightBlockSize: []int{128, 128},
			},
			StepBreakdown: &runtimecontrol.ProbeStepBreakdown{
				MoEUs:          920.5,
				TotalGPUTimeUs: 1500.0,
			},
			PluginExtensions: json.RawMessage(`{ "schemaVersion": "gpustack-forge-structural-profile/v1", "compilerState": { "maxGraphCaptureTokens": 256 } }`),
		},
	}

	buckets := buildSandboxBucketBaselineLatencies(context.Background(), payload, []string{key})
	require.Contains(t, buckets, key)
	require.NotContains(t, buckets, otherKey)
	assert.InDelta(t, 3.2, buckets[key]["num_tokens=128"], 1e-6)
	assert.InDelta(t, 1.9, buckets[key]["num_tokens=1"], 1e-6)
	assert.Len(t, buckets[key], 2)
	require.NoError(t, modelforger.ValidateBucketBaselineLatenciesUs(buckets))

	prof := buildSandboxModelProfile(context.Background(), payload)
	require.NotNil(t, prof)
	assert.Equal(t, "Qwen3MoeForCausalLM", prof.ModelClass)
	assert.True(t, prof.IsMoE)
	assert.Equal(t, 128, prof.NumExperts)
	require.NotNil(t, prof.Quantization)
	assert.Equal(t, []int{128, 128}, prof.Quantization.WeightBlockSize)
	require.NotNil(t, prof.StepBreakdown)
	assert.InDelta(t, 920.5, prof.StepBreakdown.MoEUs, 1e-6)
	assert.JSONEq(
		t,
		`{"schemaVersion":"gpustack-forge-structural-profile/v1","compilerState":{"maxGraphCaptureTokens":256}}`,
		string(prof.PluginExtensions),
	)

	// Invalid negative profile or polluted/oversized PluginExtensions drops cleanly to nil.
	badPayload := &runtimecontrol.ProbePayload{
		ModelProfile: &runtimecontrol.ProbeModelProfile{NumExperts: -1},
	}
	assert.Nil(t, buildSandboxModelProfile(context.Background(), badPayload))

	pollutedPayload := &runtimecontrol.ProbePayload{
		ModelProfile: &runtimecontrol.ProbeModelProfile{
			NumLayers:        32,
			PluginExtensions: json.RawMessage(`{"__proto__":{"polluted":true}}`),
		},
	}
	assert.Nil(t, buildSandboxModelProfile(context.Background(), pollutedPayload))

	oversizedExtPayload := &runtimecontrol.ProbePayload{
		ModelProfile: &runtimecontrol.ProbeModelProfile{
			NumLayers:        32,
			PluginExtensions: json.RawMessage(`{"blob":"` + strings.Repeat("a", modelforger.MaxModelProfilePluginExtensionsBytes) + `"}`),
		},
	}
	assert.Nil(t, buildSandboxModelProfile(context.Background(), oversizedExtPayload))
}

func TestModelDeploymentForger_PassiveEnginePluginBindingPreservation(t *testing.T) {
	now := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	promotedArtifact := "qwen-decode-forger-decode-gen-1"

	makeWindowRaw := func(ownerUID string) string {
		raw, err := json.Marshal(workercore.ModelDeploymentForgerWindow{
			Role:      "decode",
			Phase:     string(workercore.ModelDeploymentForgerRolePhaseProbing),
			OwnerUID:  ownerUID,
			Term:      3,
			StartedAt: meta.NewTime(now.Add(-10 * time.Second)),
			ExpiresAt: meta.NewTime(now.Add(50 * time.Second)),
		})
		require.NoError(t, err)
		return string(raw)
	}

	makeBindingRaw := func(name, uid string, term int64, img string, pullPolicy core.PullPolicy) string {
		raw, err := json.Marshal(workercore.ModelDeploymentForgerBinding{
			ForgerName:                  name,
			ForgerUID:                   uid,
			Term:                        term,
			EnginePluginImage:           img,
			EnginePluginImagePullPolicy: pullPolicy,
		})
		require.NoError(t, err)
		return string(raw)
	}

	makeDecisionRaw := func(uid string, term int64, artifact string) string {
		raw, err := json.Marshal(workercore.ModelDeploymentForgerDecision{
			DecisionID:      formatForgerDecisionID(uid, term, 1, now.Add(-10*time.Minute)),
			Term:            term,
			KernelArtifacts: map[string]string{"decode": artifact},
		})
		require.NoError(t, err)
		return string(raw)
	}

	cases := []struct {
		name               string
		mode               workercore.ModelDeploymentForgerMode
		suspend            bool
		runnerMode         workercore.ModelDeploymentForgerRunnerMode
		runnerImage        string
		runnerPullPolicy   core.PullPolicy
		mountedArtifact    string
		initialBinding     string
		initialDecision    string
		initialWindow      string
		withSandboxPod     bool
		withTerminalGen    bool
		unrehydratedStatus bool
		wantBindingExists  bool
		wantTerm           int64
		wantPluginImage    string
		wantPullPolicy     core.PullPolicy
		wantWindowCleared  bool
		wantSandboxGone    bool
		wantMDMutated      bool
	}{
		{
			name:              "ObserveOnly preserves binding and clears window when promoted artifact mounted",
			mode:              workercore.ModelDeploymentForgerModeObserveOnly,
			runnerMode:        workercore.ModelDeploymentForgerRunnerModeExternal,
			runnerImage:       "registry.local/forgevo:v1.0.0",
			runnerPullPolicy:  core.PullIfNotPresent,
			mountedArtifact:   promotedArtifact,
			initialBinding:    makeBindingRaw("qwen-decode-forger", "mdf-uid-1", 3, "registry.local/forgevo:v1.0.0", core.PullIfNotPresent),
			initialDecision:   makeDecisionRaw("mdf-uid-1", 3, promotedArtifact),
			initialWindow:     makeWindowRaw("mdf-uid-1"),
			withSandboxPod:    true,
			withTerminalGen:   true,
			wantBindingExists: true,
			wantTerm:          3,
			wantPluginImage:   "registry.local/forgevo:v1.0.0",
			wantPullPolicy:    core.PullIfNotPresent,
			wantWindowCleared: true,
			wantSandboxGone:   true,
		},
		{
			name:              "Shadow preserves binding and updates runner image in place without bumping Term",
			mode:              workercore.ModelDeploymentForgerModeShadow,
			runnerMode:        workercore.ModelDeploymentForgerRunnerModeExternal,
			runnerImage:       "registry.local/forgevo:v2.0.0",
			runnerPullPolicy:  core.PullAlways,
			mountedArtifact:   promotedArtifact,
			initialBinding:    makeBindingRaw("qwen-decode-forger", "mdf-uid-1", 4, "registry.local/forgevo:v1.0.0", core.PullIfNotPresent),
			initialDecision:   makeDecisionRaw("mdf-uid-1", 4, promotedArtifact),
			initialWindow:     makeWindowRaw("mdf-uid-1"),
			withTerminalGen:   true,
			wantBindingExists: true,
			wantTerm:          4,
			wantPluginImage:   "registry.local/forgevo:v2.0.0",
			wantPullPolicy:    core.PullAlways,
			wantWindowCleared: true,
		},
		{
			name:              "Suspend preserves binding clears window aborts sandbox and clears LiveGoodput",
			mode:              workercore.ModelDeploymentForgerModeActive,
			suspend:           true,
			runnerMode:        workercore.ModelDeploymentForgerRunnerModeExternal,
			runnerImage:       "registry.local/forgevo:v1.0.0",
			runnerPullPolicy:  core.PullIfNotPresent,
			mountedArtifact:   promotedArtifact,
			initialBinding:    makeBindingRaw("qwen-decode-forger", "mdf-uid-1", 2, "registry.local/forgevo:v1.0.0", core.PullIfNotPresent),
			initialDecision:   makeDecisionRaw("mdf-uid-1", 2, promotedArtifact),
			initialWindow:     makeWindowRaw("mdf-uid-1"),
			withSandboxPod:    true,
			withTerminalGen:   true,
			wantBindingExists: true,
			wantTerm:          2,
			wantPluginImage:   "registry.local/forgevo:v1.0.0",
			wantPullPolicy:    core.PullIfNotPresent,
			wantWindowCleared: true,
			wantSandboxGone:   true,
		},
		{
			name:              "ObserveOnly preserves existing EnginePluginImage when runner switches to Mock",
			mode:              workercore.ModelDeploymentForgerModeObserveOnly,
			runnerMode:        workercore.ModelDeploymentForgerRunnerModeMock,
			mountedArtifact:   promotedArtifact,
			initialBinding:    makeBindingRaw("qwen-decode-forger", "mdf-uid-1", 5, "registry.local/forgevo:v1.0.0", core.PullAlways),
			initialDecision:   makeDecisionRaw("mdf-uid-1", 5, promotedArtifact),
			withTerminalGen:   true,
			wantBindingExists: true,
			wantTerm:          5,
			wantPluginImage:   "registry.local/forgevo:v1.0.0",
			wantPullPolicy:    core.PullAlways,
			wantWindowCleared: true,
		},
		{
			name:              "ObserveOnly recovers missing binding from owned status terminal outcome",
			mode:              workercore.ModelDeploymentForgerModeObserveOnly,
			runnerMode:        workercore.ModelDeploymentForgerRunnerModeExternal,
			runnerImage:       "registry.local/forgevo:v1.1.0",
			runnerPullPolicy:  core.PullIfNotPresent,
			mountedArtifact:   promotedArtifact,
			withTerminalGen:   true,
			wantBindingExists: true,
			wantTerm:          3,
			wantPluginImage:   "registry.local/forgevo:v1.1.0",
			wantPullPolicy:    core.PullIfNotPresent,
			wantWindowCleared: true,
		},
		{
			name:               "ObserveOnly preserves binding conservatively when decision annotation is unreadable and status is unrehydrated",
			mode:               workercore.ModelDeploymentForgerModeObserveOnly,
			runnerMode:         workercore.ModelDeploymentForgerRunnerModeExternal,
			runnerImage:        "registry.local/forgevo:v1.0.0",
			runnerPullPolicy:   core.PullIfNotPresent,
			mountedArtifact:    promotedArtifact,
			initialBinding:     makeBindingRaw("qwen-decode-forger", "mdf-uid-1", 6, "registry.local/forgevo:v1.0.0", core.PullIfNotPresent),
			initialDecision:    "{corrupt-decision-json",
			withTerminalGen:    false,
			unrehydratedStatus: true,
			wantBindingExists:  true,
			wantTerm:           6,
			wantPluginImage:    "registry.local/forgevo:v1.0.0",
			wantPullPolicy:     core.PullIfNotPresent,
			wantWindowCleared:  true,
		},
		{
			name:              "ObserveOnly never mutates untouched ModelDeployment with no promoted artifact",
			mode:              workercore.ModelDeploymentForgerModeObserveOnly,
			runnerMode:        workercore.ModelDeploymentForgerRunnerModeExternal,
			runnerImage:       "registry.local/forgevo:v1.0.0",
			runnerPullPolicy:  core.PullIfNotPresent,
			mountedArtifact:   "",
			wantBindingExists: false,
			wantWindowCleared: true,
			wantMDMutated:     false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
				if tc.mountedArtifact != "" {
					d.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: tc.mountedArtifact}
				}
				d.Annotations = map[string]string{}
				if tc.initialBinding != "" {
					d.Annotations[workercore.ModelDeploymentForgerBindingAnnotationKey] = tc.initialBinding
				}
				if tc.initialDecision != "" {
					d.Annotations[workercore.ModelDeploymentForgerDecisionAnnotationKey] = tc.initialDecision
				}
				if tc.initialWindow != "" {
					d.Annotations[workercore.ModelDeploymentForgerWindowAnnotationKey] = tc.initialWindow
				}
			})

			fin := meta.NewTime(now.Add(-5 * time.Minute))
			var gens []workercore.ModelDeploymentForgerGenerationStatus
			if tc.withTerminalGen {
				gens = append(gens, workercore.ModelDeploymentForgerGenerationStatus{
					Generation:   1,
					ArtifactName: promotedArtifact,
					Outcome:      workercore.ModelDeploymentForgerGenerationOutcomePromoted,
					FinishedAt:   &fin,
				})
			}

			mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
				f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
				f.Spec.Mode = tc.mode
				f.Spec.Suspend = tc.suspend
				f.Spec.Sandbox.RunnerMode = tc.runnerMode
				if tc.runnerMode == workercore.ModelDeploymentForgerRunnerModeExternal && tc.runnerImage != "" {
					f.Spec.Sandbox.Runner = &workercore.ModelDeploymentForgerSandboxRunner{
						Image:           tc.runnerImage,
						ImagePullPolicy: tc.runnerPullPolicy,
					}
				} else {
					f.Spec.Sandbox.Runner = nil
				}
				f.Status.Binding = &workercore.ModelDeploymentForgerBindingStatus{
					TargetUID:  string(md.UID),
					TargetName: md.Name,
					Term:       3,
				}
				rs := workercore.ModelDeploymentForgerRoleStatus{
					Name:                 "decode",
					Phase:                workercore.ModelDeploymentForgerRolePhaseIdle,
					ActiveGeneration:     1,
					ActiveKernelArtifact: tc.mountedArtifact,
					Generations:          gens,
					SLOState: &workercore.ModelDeploymentForgerRoleSLOStatus{
						LiveGoodput: &workercore.ModelDeploymentForgerGoodputBaseline{
							SampleCount:   50,
							ServingSLOMet: true,
						},
					},
				}
				if tc.withSandboxPod {
					rs.Phase = workercore.ModelDeploymentForgerRolePhaseForging
					rs.ActiveSandbox = &workercore.ModelDeploymentForgerSandboxStatus{
						PodName: "forge-sb-passive",
						PodUID:  "sb-uid-passive",
					}
				}
				if !tc.unrehydratedStatus {
					f.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{rs}
				}
			})

			objs := []ctrlcli.Object{md, mdf}
			if tc.withSandboxPod {
				objs = append(objs, &core.Pod{
					ObjectMeta: meta.ObjectMeta{
						Name:      "forge-sb-passive",
						Namespace: mdf.Namespace,
						UID:       "sb-uid-passive",
						Labels: map[string]string{
							modelforger.SandboxLabelName:     "model-deployment-forger",
							modelforger.SandboxLabelInstance: modelforger.SafeLabelValue(mdf.Name),
						},
					},
				})
			}

			var mdUpdates atomic.Int32
			baseCli := newForgerTestFakeClient(objs...)
			cli := interceptor.NewClient(baseCli.(ctrlcli.WithWatch), interceptor.Funcs{
				Update: func(ctx context.Context, c ctrlcli.WithWatch, obj ctrlcli.Object, opts ...ctrlcli.UpdateOption) error {
					if _, isMD := obj.(*workercore.ModelDeployment); isMD {
						mdUpdates.Add(1)
					}
					return c.Update(ctx, obj, opts...)
				},
			})

			r := &ModelDeploymentForgerReconciler{
				Client:        cli,
				APIReader:     cli,
				Recorder:      ctrlrecord.NewFakeRecorder(32),
				Now:           func() time.Time { return now },
				OperatorImage: "gpustack/gpustack-operator:test",
			}
			req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}
			_, err := r.Reconcile(context.Background(), req)
			require.NoError(t, err)

			var liveMD workercore.ModelDeployment
			require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(md), &liveMD))
			if tc.wantWindowCleared {
				assert.Empty(t, liveMD.Annotations[workercore.ModelDeploymentForgerWindowAnnotationKey])
			}
			if !tc.wantBindingExists {
				assert.Empty(t, liveMD.Annotations[workercore.ModelDeploymentForgerBindingAnnotationKey])
				if !tc.wantMDMutated {
					assert.Equal(t, int32(0), mdUpdates.Load(), "untouched target ModelDeployment must not be mutated")
				}
				return
			}

			binding, hasBinding, bindErr := readForgerBinding(&liveMD)
			require.NoError(t, bindErr)
			require.True(t, hasBinding)
			assert.Equal(t, tc.wantTerm, binding.Term)
			assert.Equal(t, tc.wantPluginImage, binding.EnginePluginImage)
			assert.Equal(t, tc.wantPullPolicy, binding.EnginePluginImagePullPolicy)

			if tc.wantSandboxGone {
				assert.True(t, kerrors.IsNotFound(cli.Get(context.Background(), ctrlcli.ObjectKey{Namespace: mdf.Namespace, Name: "forge-sb-passive"}, &core.Pod{})))
			}

			// Steady second reconcile must not mutate md or bump Term.
			beforeSecond := mdUpdates.Load()
			_, err = r.Reconcile(context.Background(), req)
			require.NoError(t, err)
			assert.Equal(t, beforeSecond, mdUpdates.Load(), "steady passive reconcile must not rewrite forger-binding")
			require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(md), &liveMD))
			binding2, hasBinding2, bindErr2 := readForgerBinding(&liveMD)
			require.NoError(t, bindErr2)
			require.True(t, hasBinding2)
			assert.Equal(t, tc.wantTerm, binding2.Term)

			if tc.suspend {
				var liveMDF workercore.ModelDeploymentForger
				require.NoError(t, cli.Get(context.Background(), req.NamespacedName, &liveMDF))
				rs := findForgerRoleStatus(&liveMDF, "decode")
				require.NotNil(t, rs)
				require.NotNil(t, rs.SLOState)
				assert.Nil(t, rs.SLOState.LiveGoodput, "Suspend must clear LiveGoodput")
			}
		})
	}
}

func TestModelDeploymentForgerReforgePromotedMoEKernelWhenSLOBelow(t *testing.T) {
	moeKey := "vllm/0.19/nvidia/sm_90a/moe_fused_block/289038ca00000001"
	moeGemmKey := buildTestKernelKey(t, modelkernelkey.OpFamilyMoEGroupedGEMM, 4096)
	moePermKey := buildTestKernelKey(t, modelkernelkey.OpFamilyMoEPermuteUnpermute, 4096)
	rmsKey := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	fusedAddKey := buildTestKernelKey(t, modelkernelkey.OpFamilyFusedAddRMSNorm, 4096)
	ropeKey := buildTestKernelKey(t, modelkernelkey.OpFamilyRopeKVAppend, 4096)

	mkaDigest1 := "sha256:" + strings.Repeat("a", 64)
	dispDigest1 := "sha256:" + strings.Repeat("b", 64)
	curNow := time.Date(2026, 12, 23, 8, 0, 0, 0, time.UTC)

	sentinel := newMockSentinelServer(t, moeKey)
	sentinel.DefaultDispatchDigest = dispDigest1
	sentinel.DefaultLoadedKeys = []string{moeKey}
	sentinel.ProbePayload.Bottlenecks = []runtimecontrol.ProbeBottleneck{
		{
			LocalKernelKey:      moeKey,
			OpFamily:            modelkernelkey.OpFamilyMoEFusedBlock,
			GPUTimeUs:           4800.0,
			GPUTimeSharePercent: 48.0,
			CallCount:           32,
		},
		{
			LocalKernelKey:      rmsKey,
			OpFamily:            modelkernelkey.OpFamilyRMSNorm,
			GPUTimeUs:           200.0,
			GPUTimeSharePercent: 2.0,
			CallCount:           32,
		},
		{
			LocalKernelKey:      fusedAddKey,
			OpFamily:            modelkernelkey.OpFamilyFusedAddRMSNorm,
			GPUTimeUs:           140.0,
			GPUTimeSharePercent: 1.4,
			CallCount:           32,
		},
		{
			LocalKernelKey:      ropeKey,
			OpFamily:            modelkernelkey.OpFamilyRopeKVAppend,
			GPUTimeUs:           100.0,
			GPUTimeSharePercent: 1.0,
			CallCount:           32,
		},
	}
	sentinel.ProbePayload.Capabilities = &runtimecontrol.ProbeCapabilities{
		OpHooks: map[string]string{
			modelkernelkey.OpFamilyMoEFusedBlock:       "serving_hooked",
			modelkernelkey.OpFamilyMoEGroupedGEMM:      "serving_hooked",
			modelkernelkey.OpFamilyMoEPermuteUnpermute: "serving_hooked",
			modelkernelkey.OpFamilyRMSNorm:             "serving_hooked",
			modelkernelkey.OpFamilyFusedAddRMSNorm:     "serving_hooked",
			modelkernelkey.OpFamilyRopeKVAppend:        "serving_hooked",
		},
	}
	sentinel.ProbePayload.WindowMetrics = &runtimecontrol.ProbeWindowMetrics{
		WindowElapsedUs:            60_000_000,
		StepCount:                  120,
		IsSaturated:                true,
		NonOverlappedShareInterval: []float64{0.524, 0.524},
		StageBaselines: []runtimecontrol.ProbeStageBaseline{{
			StageID:    "step",
			MeanStepUs: 10000.0,
			StepCount:  120,
		}},
	}

	node0 := newForgerTestNode("node-0")
	nms0 := &workercore.NodeModelStore{
		ObjectMeta: meta.ObjectMeta{Name: "node-0"},
		Spec:       workercore.NodeModelStoreSpec{PeerSyncEnabled: ptr.To(true)},
		Status: workercore.NodeModelStoreStatus{
			Models: []workercore.NodeModelStoreModel{
				{Digest: mkaDigest1, State: workercore.NodeModelStoreModelStateReady, Source: workercore.NodeModelStoreModelSourceForge},
			},
		},
	}

	mka1Name := "qwen-decode-forger-decode-gen-1"
	mka1 := &workercore.ModelKernelArtifact{
		ObjectMeta: meta.ObjectMeta{
			Namespace: "team-a",
			Name:      mka1Name,
			Labels: map[string]string{
				modelforger.SandboxLabelRole: "decode",
			},
		},
		Spec: workercore.ModelKernelArtifactSpec{
			Source: workercore.ModelKernelArtifactSource{
				NodeStore: &workercore.ModelKernelArtifactNodeStoreSource{
					ManifestDigest: mkaDigest1,
					SeedNode:       "node-0",
					ForgerRef:      workercore.ModelKernelArtifactForgerReference{Name: "qwen-decode-forger"},
				},
			},
			Compatibility: workercore.ModelKernelArtifactCompatibility{
				Engine:        "vLLM",
				EngineVersion: "0.19",
				Manufacturer:  nodefeature.ManufacturerNVIDIA,
				Architecture:  "sm_90a",
				KernelKeys:    []string{moeKey},
			},
		},
		Status: workercore.ModelKernelArtifactStatus{
			Resolved: &workercore.ModelKernelArtifactResolved{
				ManifestDigest:         mkaDigest1,
				DispatchManifestDigest: dispDigest1,
				ResolvedTime:           meta.NewTime(curNow.Add(-20 * time.Minute)),
				DigestSource:           workercore.ModelKernelArtifactDigestSourceForge,
			},
			Nodes: &workercore.ModelArtifactNodes{Ready: 1},
		},
	}
	ModelKernelArtifactConditionResolved.True(mka1, workercore.ModelKernelArtifactReasonResolved, "ready")

	md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		d.Spec.Roles[0].Replicas = 1
		d.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: mka1Name}
	})

	topo, topoDigest := buildForgeTopologyContext(md, &md.Spec.Roles[0])
	mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
		f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
		f.Spec.Mode = workercore.ModelDeploymentForgerModeActive
		f.Spec.Probe.CooldownSeconds = 60
		f.Spec.Roles[0].MaxKernelsPerGeneration = 4
		f.Spec.Roles[0].SLO = &workercore.ModelDeploymentForgerRoleSLOSpec{
			Scope:                           workercore.ModelDeploymentForgerSLOScopeRole,
			WindowSeconds:                   60,
			Metric:                          workercore.ModelDeploymentForgerSLOMetricGoodput,
			TargetGenerationTokensPerSecond: ptr.To(resource.MustParse("100")),
		}
		f.Spec.Rollout.SLOGate = &workercore.ModelDeploymentForgerSLOGateSpec{
			MaxReopenAttempts:   ptr.To[int32](3),
			ReopenWindowSeconds: 86400,
		}
		f.Status.Binding = &workercore.ModelDeploymentForgerBindingStatus{
			TargetUID:  string(md.UID),
			TargetName: md.Name,
			Term:       1,
		}
	})
	sloCtx := resolveForgeSLOContext(context.Background(), nil, md, &mdf.Spec.Roles[0], &md.Spec.Roles[0], topo, nil)
	require.NotNil(t, sloCtx)
	prevTime := meta.NewTime(curNow.Add(-5 * time.Minute))
	mdf.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
		Name:                 "decode",
		Phase:                workercore.ModelDeploymentForgerRolePhaseIdle,
		ActiveGeneration:     1,
		ActiveKernelArtifact: mka1Name,
		Generations: []workercore.ModelDeploymentForgerGenerationStatus{{
			Generation:     1,
			ArtifactName:   mka1Name,
			ManifestDigest: mkaDigest1,
			Outcome:        workercore.ModelDeploymentForgerGenerationOutcomePromoted,
			StartedAt:      &prevTime,
			FinishedAt:     &prevTime,
		}},
		SLOState: &workercore.ModelDeploymentForgerRoleSLOStatus{
			SLOFingerprint: sloCtx.SLOFingerprint,
			PromotedGoodputBaseline: &workercore.ModelDeploymentForgerGoodputBaseline{
				ObservedAt:             &prevTime,
				PromotedManifestDigest: mkaDigest1,
				PromotedTopologyDigest: topoDigest,
				SampleCount:            40,
			},
		},
	}}

	bindingRaw, err := json.Marshal(workercore.ModelDeploymentForgerBinding{
		ForgerName: mdf.Name,
		ForgerUID:  string(mdf.UID),
		Term:       1,
	})
	require.NoError(t, err)
	if md.Annotations == nil {
		md.Annotations = map[string]string{}
	}
	md.Annotations[workercore.ModelDeploymentForgerBindingAnnotationKey] = string(bindingRaw)

	leaderPod := &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Namespace: md.Namespace,
			Name:      "qwen-decode-0",
			UID:       "pod-leader-0",
			Labels: map[string]string{
				modelDeploymentLabelKeyName:      modelDeploymentLabelValueName,
				modelDeploymentLabelKeyInstance:  md.Name,
				modelDeploymentLabelKeyComponent: "decode",
			},
		},
		Spec: core.PodSpec{
			NodeName: "node-0",
			Containers: []core.Container{{
				Name:  modelDeploymentMainContainerName,
				Image: md.Spec.Engine.Image,
			}},
		},
	}

	cli := newForgerTestFakeClient(node0, nms0, mka1, md, mdf, leaderPod)
	markServingPodReadyEligible(t, cli, leaderPod, "node-0", sentinel.Host, sentinel.Port)

	goodputCli := &staticGoodputClient{
		resp: &runtimecontrol.GoodputWindowResponse{
			BootID:                                "boot-leader-1",
			WindowSeconds:                         60,
			TotalCompleted:                        40,
			NGood:                                 40,
			GoodputRequestsPerSecond:              0.8,
			GoodputGenerationTokensPerSecond:      80.0,
			GoodputGenerationTokensPerSecondCILow: 75.0,
			TTFTMilliseconds:                      200.0,
			TTFTMillisecondsCIHigh:                220.0,
			ITLMilliseconds:                       20.0,
			ITLMillisecondsCIHigh:                 24.0,
			ErrorRate:                             0.0,
			ErrorCIHigh:                           0.01,
		},
	}

	rec := newForgeStateReconciler(cli, &recordingIngestClient{}, curNow)
	recorder := ctrlrecord.NewFakeRecorder(32)
	rec.Recorder = recorder
	rec.Now = func() time.Time { return curNow }
	rec.GoodputClient = goodputCli

	ctx := context.Background()
	req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}
	runProbePass := func() {
		t.Helper()
		for range 2 {
			_, err := rec.Reconcile(ctx, req)
			require.NoError(t, err)
		}
	}

	// Window 1 (DeficitWindows == 1): total share 52.4% can close 1.25x deficit, but unforged
	// side-ops (4.4%) alone cannot -> defer with AwaitingSustainedSLODeficit, stay Idle,
	// burn zero generations and zero reopen attempts, emit no SLOGapUnreachableByKernel.
	runProbePass()

	var liveMDF workercore.ModelDeploymentForger
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	rs := findForgerRoleStatus(&liveMDF, "decode")
	require.NotNil(t, rs)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
	assert.Nil(t, rs.ActiveSandbox, "Window 1 must not launch a futile side-op sandbox")
	assert.Equal(t, int64(1), rs.ActiveGeneration, "Window 1 deferral must burn zero generations")
	require.Len(t, rs.Generations, 1, "Window 1 must not record SLOGapUnreachableByKernel or Skipped generation")
	require.NotNil(t, rs.SLOState)
	assert.Equal(t, int32(0), rs.SLOState.ReopenAttempts)
	require.NotNil(t, rs.SLOState.LiveGoodput)
	assert.Equal(t, int32(1), rs.SLOState.LiveGoodput.DeficitWindows)

	var sawDeferEvent bool
	for len(recorder.Events) > 0 {
		ev := <-recorder.Events
		assert.NotContains(t, ev, workercore.ModelDeploymentForgerReasonSLOGapUnreachableByKernel)
		if strings.Contains(ev, "AwaitingSustainedSLODeficit") {
			sawDeferEvent = true
		}
	}
	assert.True(t, sawDeferEvent, "Window 1 must emit AwaitingSustainedSLODeficit normal event")

	// Window 2 (after cooldown, DeficitWindows == 2): include redundant MoE constituent keys
	// alongside moe_fused_block to verify constituent suppression during reopen.
	sentinel.mu.Lock()
	sentinel.ProbePayload.Bottlenecks = append(sentinel.ProbePayload.Bottlenecks,
		runtimecontrol.ProbeBottleneck{
			LocalKernelKey:      moeGemmKey,
			OpFamily:            modelkernelkey.OpFamilyMoEGroupedGEMM,
			GPUTimeUs:           3000.0,
			GPUTimeSharePercent: 30.0,
			CallCount:           32,
		},
		runtimecontrol.ProbeBottleneck{
			LocalKernelKey:      moePermKey,
			OpFamily:            modelkernelkey.OpFamilyMoEPermuteUnpermute,
			GPUTimeUs:           1800.0,
			GPUTimeSharePercent: 18.0,
			CallCount:           32,
		},
	)
	sentinel.mu.Unlock()

	// After quarantining moe_fused_block (coveredKeys now empty, DeficitWindows reset to 0 on prior reopen),
	// explicit SLO requires 2 consecutive deficit windows before launching the fallback generation.
	curNow = curNow.Add(90 * time.Second)
	runProbePass()
	curNow = curNow.Add(90 * time.Second)
	runProbePass()

	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	rs = findForgerRoleStatus(&liveMDF, "decode")
	require.NotNil(t, rs)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseForging, rs.Phase)
	assert.Equal(t, int64(2), rs.ActiveGeneration)
	require.NotNil(t, rs.ActiveSandbox)
	require.NotNil(t, rs.SLOState)
	assert.Equal(t, int32(1), rs.SLOState.ReopenAttempts)
	assert.NotNil(t, rs.SLOState.LastReopenTime)

	var gen2CM core.ConfigMap
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKey{Namespace: md.Namespace, Name: rs.ActiveSandbox.ConfigMapName}, &gen2CM))
	var freq2 modelforger.ForgeRequest
	require.NoError(t, json.Unmarshal([]byte(gen2CM.Data[modelforger.ForgeRequestFileName]), &freq2))
	require.NotEmpty(t, freq2.TargetKernelKeys)
	assert.Equal(t, moeKey, freq2.TargetKernelKeys[0], "dominant promoted moe_fused_block must be TargetKernelKeys[0]")
	assert.NotContains(t, freq2.TargetKernelKeys, moeGemmKey, "redundant moe_grouped_gemm must be suppressed when moe_fused_block is selected")
	assert.NotContains(t, freq2.TargetKernelKeys, moePermKey, "redundant moe_permute_unpermute must be suppressed when moe_fused_block is selected")
	assert.Equal(t, []string{moeKey}, freq2.ActiveKernelKeys)
	assert.Equal(t, mkaDigest1, freq2.ActiveKernelArtifact)

	// When moe_fused_block is quarantined, constituent moe_grouped_gemm / moe_permute_unpermute
	// remain eligible fallback targets rather than being suppressed.
	var curMKA1 workercore.ModelKernelArtifact
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKey{Namespace: md.Namespace, Name: mka1Name}, &curMKA1))
	curMKA1.Status.Quarantined = true
	require.NoError(t, cli.Status().Update(ctx, &curMKA1))
	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	rs = findForgerRoleStatus(&liveMDF, "decode")
	rs.Phase = workercore.ModelDeploymentForgerRolePhaseIdle
	rs.ActiveSandbox = nil
	require.NoError(t, cli.Status().Update(ctx, &liveMDF))

	// After quarantining moe_fused_block (coveredKeys now empty, DeficitWindows reset to 0 on prior reopen),
	// explicit SLO requires 2 consecutive deficit windows before launching the fallback generation.
	curNow = curNow.Add(90 * time.Second)
	runProbePass()
	curNow = curNow.Add(90 * time.Second)
	runProbePass()

	require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
	rs = findForgerRoleStatus(&liveMDF, "decode")
	require.NotNil(t, rs)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseForging, rs.Phase)
	require.NotNil(t, rs.ActiveSandbox)
	var gen3CM core.ConfigMap
	require.NoError(t, cli.Get(ctx, ctrlcli.ObjectKey{Namespace: md.Namespace, Name: rs.ActiveSandbox.ConfigMapName}, &gen3CM))
	var freq3 modelforger.ForgeRequest
	require.NoError(t, json.Unmarshal([]byte(gen3CM.Data[modelforger.ForgeRequestFileName]), &freq3))
	assert.NotContains(t, freq3.TargetKernelKeys, moeKey)
	assert.Contains(t, freq3.TargetKernelKeys, moeGemmKey, "quarantined moe_fused_block must allow moe_grouped_gemm fallback")
	assert.Contains(t, freq3.TargetKernelKeys, moePermKey, "quarantined moe_fused_block must allow moe_permute_unpermute fallback")

	// Transient API errors while reading the active ModelKernelArtifact must propagate so
	// launchForgeSandbox requeues instead of degrading activeKernelKeys to empty.
	transientErr := errors.New("apiserver temporary unavailable")
	errCli := interceptor.NewClient(cli.(ctrlcli.WithWatch), interceptor.Funcs{
		Get: func(ctx context.Context, c ctrlcli.WithWatch, key ctrlcli.ObjectKey, obj ctrlcli.Object, opts ...ctrlcli.GetOption) error {
			if _, isMKA := obj.(*workercore.ModelKernelArtifact); isMKA {
				return transientErr
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})
	errRec := &ModelDeploymentForgerReconciler{Client: errCli, APIReader: errCli}
	_, _, gotErr := errRec.resolveActiveKernelArtifactForLaunch(ctx, &liveMDF, &md.Spec.Roles[0], modelkernelkey.CompatibilityTarget{
		Engine:        "vLLM",
		EngineVersion: "0.19",
		Manufacturer:  nodefeature.ManufacturerNVIDIA,
		Arch:          "sm_90a",
	})
	require.ErrorIs(t, gotErr, transientErr)
}

func TestModelDeploymentForgerReforgeTerminatesWithoutInfiniteLoop(t *testing.T) {
	moeKey := "vllm/0.19/nvidia/sm_90a/moe_fused_block/289038ca00000001"
	rmsKey := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	mkaDigest1 := "sha256:" + strings.Repeat("1", 64)
	mkaDigest2 := "sha256:" + strings.Repeat("2", 64)
	mkaDigest3 := "sha256:" + strings.Repeat("3", 64)
	dispDigest1 := "sha256:" + strings.Repeat("d", 64)

	buildFixture := func(
		t *testing.T,
		shareInterval []float64,
		bottlenecks []runtimecontrol.ProbeBottleneck,
		maxReopen int32,
		goodputGenTPS float64,
		goodputGenTPSCILow float64,
	) (
		context.Context,
		ctrlcli.Client,
		*ModelDeploymentForgerReconciler,
		*workercore.ModelDeployment,
		*workercore.ModelDeploymentForger,
		*staticGoodputClient,
		*time.Time,
	) {
		t.Helper()
		curNow := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
		sentinel := newMockSentinelServer(t, moeKey)
		sentinel.DefaultDispatchDigest = dispDigest1
		sentinel.DefaultLoadedKeys = []string{moeKey}
		sentinel.ProbePayload.Bottlenecks = bottlenecks
		sentinel.ProbePayload.Capabilities = &runtimecontrol.ProbeCapabilities{
			OpHooks: map[string]string{
				modelkernelkey.OpFamilyMoEFusedBlock: "serving_hooked",
				modelkernelkey.OpFamilyRMSNorm:       "serving_hooked",
			},
		}
		sentinel.ProbePayload.WindowMetrics = &runtimecontrol.ProbeWindowMetrics{
			WindowElapsedUs:            60_000_000,
			StepCount:                  120,
			IsSaturated:                true,
			NonOverlappedShareInterval: shareInterval,
			StageBaselines: []runtimecontrol.ProbeStageBaseline{{
				StageID:    "step",
				MeanStepUs: 10000.0,
				StepCount:  120,
			}},
		}

		node0 := newForgerTestNode("node-0")
		nms0 := &workercore.NodeModelStore{
			ObjectMeta: meta.ObjectMeta{Name: "node-0"},
			Spec:       workercore.NodeModelStoreSpec{PeerSyncEnabled: ptr.To(true)},
			Status: workercore.NodeModelStoreStatus{
				Models: []workercore.NodeModelStoreModel{
					{Digest: mkaDigest1, State: workercore.NodeModelStoreModelStateReady, Source: workercore.NodeModelStoreModelSourceForge},
				},
			},
		}
		mka1Name := "qwen-decode-forger-decode-gen-1"
		mka1 := &workercore.ModelKernelArtifact{
			ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: mka1Name},
			Spec: workercore.ModelKernelArtifactSpec{
				Source: workercore.ModelKernelArtifactSource{
					NodeStore: &workercore.ModelKernelArtifactNodeStoreSource{
						ManifestDigest: mkaDigest1,
						SeedNode:       "node-0",
					},
				},
				Compatibility: workercore.ModelKernelArtifactCompatibility{
					Engine:        "vLLM",
					EngineVersion: "0.19",
					Manufacturer:  nodefeature.ManufacturerNVIDIA,
					Architecture:  "sm_90a",
					KernelKeys:    []string{moeKey},
				},
			},
			Status: workercore.ModelKernelArtifactStatus{
				Resolved: &workercore.ModelKernelArtifactResolved{
					ManifestDigest:         mkaDigest1,
					DispatchManifestDigest: dispDigest1,
					ResolvedTime:           meta.NewTime(curNow.Add(-20 * time.Minute)),
					DigestSource:           workercore.ModelKernelArtifactDigestSourceForge,
				},
				Nodes: &workercore.ModelArtifactNodes{Ready: 1},
			},
		}
		ModelKernelArtifactConditionResolved.True(mka1, workercore.ModelKernelArtifactReasonResolved, "ready")

		md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
			d.Spec.Roles[0].Replicas = 1
			d.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: mka1Name}
		})
		topo, topoDigest := buildForgeTopologyContext(md, &md.Spec.Roles[0])
		mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
			f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
			f.Spec.Mode = workercore.ModelDeploymentForgerModeActive
			f.Spec.Probe.CooldownSeconds = 60
			f.Spec.Roles[0].SLO = &workercore.ModelDeploymentForgerRoleSLOSpec{
				Scope:                           workercore.ModelDeploymentForgerSLOScopeRole,
				WindowSeconds:                   60,
				Metric:                          workercore.ModelDeploymentForgerSLOMetricGoodput,
				TargetGenerationTokensPerSecond: ptr.To(resource.MustParse("100")),
			}
			f.Spec.Rollout.SLOGate = &workercore.ModelDeploymentForgerSLOGateSpec{
				MaxReopenAttempts:   ptr.To(maxReopen),
				ReopenWindowSeconds: 86400,
			}
			f.Status.Binding = &workercore.ModelDeploymentForgerBindingStatus{
				TargetUID:  string(md.UID),
				TargetName: md.Name,
				Term:       1,
			}
		})
		sloCtx := resolveForgeSLOContext(context.Background(), nil, md, &mdf.Spec.Roles[0], &md.Spec.Roles[0], topo, nil)
		require.NotNil(t, sloCtx)
		prevTime := meta.NewTime(curNow.Add(-5 * time.Minute))
		mdf.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
			Name:                 "decode",
			Phase:                workercore.ModelDeploymentForgerRolePhaseIdle,
			ActiveGeneration:     1,
			ActiveKernelArtifact: mka1Name,
			Generations: []workercore.ModelDeploymentForgerGenerationStatus{{
				Generation:     1,
				ArtifactName:   mka1Name,
				ManifestDigest: mkaDigest1,
				Outcome:        workercore.ModelDeploymentForgerGenerationOutcomePromoted,
				StartedAt:      &prevTime,
				FinishedAt:     &prevTime,
			}},
			SLOState: &workercore.ModelDeploymentForgerRoleSLOStatus{
				SLOFingerprint: sloCtx.SLOFingerprint,
				PromotedGoodputBaseline: &workercore.ModelDeploymentForgerGoodputBaseline{
					ObservedAt:             &prevTime,
					PromotedManifestDigest: mkaDigest1,
					PromotedTopologyDigest: topoDigest,
					SampleCount:            40,
				},
			},
		}}
		bindingRaw, err := json.Marshal(workercore.ModelDeploymentForgerBinding{
			ForgerName: mdf.Name,
			ForgerUID:  string(mdf.UID),
			Term:       1,
		})
		require.NoError(t, err)
		if md.Annotations == nil {
			md.Annotations = map[string]string{}
		}
		md.Annotations[workercore.ModelDeploymentForgerBindingAnnotationKey] = string(bindingRaw)

		leaderPod := &core.Pod{
			ObjectMeta: meta.ObjectMeta{
				Namespace: md.Namespace,
				Name:      "qwen-decode-0",
				UID:       "pod-leader-0",
				Labels: map[string]string{
					modelDeploymentLabelKeyName:      modelDeploymentLabelValueName,
					modelDeploymentLabelKeyInstance:  md.Name,
					modelDeploymentLabelKeyComponent: "decode",
				},
			},
			Spec: core.PodSpec{
				NodeName: "node-0",
				Containers: []core.Container{{
					Name:  modelDeploymentMainContainerName,
					Image: md.Spec.Engine.Image,
				}},
			},
		}

		cli := newForgerTestFakeClient(node0, nms0, mka1, md, mdf, leaderPod)
		markServingPodReadyEligible(t, cli, leaderPod, "node-0", sentinel.Host, sentinel.Port)

		gwCli := &staticGoodputClient{
			resp: &runtimecontrol.GoodputWindowResponse{
				BootID:                                "boot-leader-1",
				WindowSeconds:                         60,
				TotalCompleted:                        40,
				NGood:                                 40,
				GoodputRequestsPerSecond:              0.8,
				GoodputGenerationTokensPerSecond:      goodputGenTPS,
				GoodputGenerationTokensPerSecondCILow: goodputGenTPSCILow,
				TTFTMilliseconds:                      200.0,
				TTFTMillisecondsCIHigh:                220.0,
				ITLMilliseconds:                       20.0,
				ITLMillisecondsCIHigh:                 24.0,
				ErrorRate:                             0.0,
				ErrorCIHigh:                           0.01,
			},
		}
		rec := newForgeStateReconciler(cli, &recordingIngestClient{}, curNow)
		rec.Now = func() time.Time { return curNow }
		rec.GoodputClient = gwCli
		return context.Background(), cli, rec, md, mdf, gwCli, &curNow
	}

	t.Run("total Amdahl unreachable emits SLOGapUnreachableByKernel immediately", func(t *testing.T) {
		ctx, cli, rec, _, mdf, _, _ := buildFixture(
			t,
			[]float64{0.045, 0.045},
			[]runtimecontrol.ProbeBottleneck{
				{LocalKernelKey: moeKey, OpFamily: modelkernelkey.OpFamilyMoEFusedBlock, GPUTimeUs: 250.0, GPUTimeSharePercent: 2.5, CallCount: 32},
				{LocalKernelKey: rmsKey, OpFamily: modelkernelkey.OpFamilyRMSNorm, GPUTimeUs: 200.0, GPUTimeSharePercent: 2.0, CallCount: 32},
			},
			3,
			80.0,
			75.0,
		)
		req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}
		for range 2 {
			_, err := rec.Reconcile(ctx, req)
			require.NoError(t, err)
		}

		var liveMDF workercore.ModelDeploymentForger
		require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
		rs := findForgerRoleStatus(&liveMDF, "decode")
		require.NotNil(t, rs)
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
		assert.Nil(t, rs.ActiveSandbox)
		require.NotEmpty(t, rs.Generations)
		lastGen := rs.Generations[len(rs.Generations)-1]
		assert.Equal(t, workercore.ModelDeploymentForgerGenerationOutcomeSkipped, lastGen.Outcome)
		assert.Equal(t, workercore.ModelDeploymentForgerReasonSLOGapUnreachableByKernel, lastGen.Reason)
	})

	t.Run("sub-target promotion preserves ReopenAttempts until ReopenBudgetExhausted", func(t *testing.T) {
		ctx, cli, rec, md, mdf, gwCli, curNow := buildFixture(
			t,
			[]float64{0.524, 0.524},
			[]runtimecontrol.ProbeBottleneck{
				{LocalKernelKey: moeKey, OpFamily: modelkernelkey.OpFamilyMoEFusedBlock, GPUTimeUs: 4800.0, GPUTimeSharePercent: 48.0, CallCount: 32},
				{LocalKernelKey: rmsKey, OpFamily: modelkernelkey.OpFamilyRMSNorm, GPUTimeUs: 200.0, GPUTimeSharePercent: 2.0, CallCount: 32},
			},
			2,
			80.0,
			75.0,
		)
		req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}
		runProbePass := func() {
			t.Helper()
			for range 2 {
				_, err := rec.Reconcile(ctx, req)
				require.NoError(t, err)
			}
		}

		// Reopen cycle 1: Window 1 defers -> Window 2 reopens (ReopenAttempts == 1).
		runProbePass()
		*curNow = curNow.Add(90 * time.Second)
		runProbePass()

		var liveMDF workercore.ModelDeploymentForger
		require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
		rs := findForgerRoleStatus(&liveMDF, "decode")
		require.NotNil(t, rs)
		require.Equal(t, int32(1), rs.SLOState.ReopenAttempts)

		// Promote marginal digest-v2 while live Goodput (84 < 100) still misses SLO ->
		// ReopenAttempts MUST remain 1 (never reset on sub-target digest change).
		gwCli.resp.GoodputGenerationTokensPerSecond = 84.0
		gwCli.resp.GoodputGenerationTokensPerSecondCILow = 80.0
		rec.updateRoleSLOStateOnPromotion(ctx, &liveMDF, md, &liveMDF.Spec.Roles[0], &md.Spec.Roles[0], rs, mkaDigest2, *curNow)
		assert.Equal(t, int32(1), rs.SLOState.ReopenAttempts, "sub-target promotion must not reset ReopenAttempts")
		assert.NotNil(t, rs.SLOState.LastReopenTime)
		rs.Phase = workercore.ModelDeploymentForgerRolePhaseIdle
		rs.ActiveSandbox = nil
		require.NoError(t, cli.Status().Update(ctx, &liveMDF))

		// Reopen cycle 2: Window 1 defers -> Window 2 reopens (ReopenAttempts == 2).
		*curNow = curNow.Add(90 * time.Second)
		runProbePass()
		*curNow = curNow.Add(90 * time.Second)
		runProbePass()

		require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
		rs = findForgerRoleStatus(&liveMDF, "decode")
		require.NotNil(t, rs)
		require.Equal(t, int32(2), rs.SLOState.ReopenAttempts)

		// Promote marginal digest-v3 still below target (86 < 100) -> ReopenAttempts stays 2.
		gwCli.resp.GoodputGenerationTokensPerSecond = 86.0
		gwCli.resp.GoodputGenerationTokensPerSecondCILow = 82.0
		rec.updateRoleSLOStateOnPromotion(ctx, &liveMDF, md, &liveMDF.Spec.Roles[0], &md.Spec.Roles[0], rs, mkaDigest3, *curNow)
		assert.Equal(t, int32(2), rs.SLOState.ReopenAttempts)
		rs.Phase = workercore.ModelDeploymentForgerRolePhaseIdle
		rs.ActiveSandbox = nil
		require.NoError(t, cli.Status().Update(ctx, &liveMDF))

		// Reopen cycle 3: Window 1 defers -> Window 2 hits ReopenBudgetExhausted deterministically!
		*curNow = curNow.Add(90 * time.Second)
		runProbePass()
		*curNow = curNow.Add(90 * time.Second)
		runProbePass()

		require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
		rs = findForgerRoleStatus(&liveMDF, "decode")
		require.NotNil(t, rs)
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
		assert.Nil(t, rs.ActiveSandbox)
		assert.Equal(t, int32(2), rs.SLOState.ReopenAttempts)
		lastGen := rs.Generations[len(rs.Generations)-1]
		assert.Equal(t, workercore.ModelDeploymentForgerGenerationOutcomeSkipped, lastGen.Outcome)
		assert.Equal(t, workercore.ModelDeploymentForgerReasonReopenBudgetExhausted, lastGen.Reason)
	})

	t.Run("promotion meeting SLO resets ReopenAttempts and holds with SLOMet", func(t *testing.T) {
		ctx, cli, rec, md, mdf, gwCli, curNow := buildFixture(
			t,
			[]float64{0.524, 0.524},
			[]runtimecontrol.ProbeBottleneck{
				{LocalKernelKey: moeKey, OpFamily: modelkernelkey.OpFamilyMoEFusedBlock, GPUTimeUs: 4800.0, GPUTimeSharePercent: 48.0, CallCount: 32},
				{LocalKernelKey: rmsKey, OpFamily: modelkernelkey.OpFamilyRMSNorm, GPUTimeUs: 200.0, GPUTimeSharePercent: 2.0, CallCount: 32},
			},
			2,
			80.0,
			75.0,
		)
		req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}
		runProbePass := func() {
			t.Helper()
			for range 2 {
				_, err := rec.Reconcile(ctx, req)
				require.NoError(t, err)
			}
		}

		// Consume one reopen attempt first.
		runProbePass()
		*curNow = curNow.Add(90 * time.Second)
		runProbePass()

		var liveMDF workercore.ModelDeploymentForger
		require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
		rs := findForgerRoleStatus(&liveMDF, "decode")
		require.NotNil(t, rs)
		require.Equal(t, int32(1), rs.SLOState.ReopenAttempts)

		// Promote digest-v2 where serving Goodput meets SLO (110 >= 100, CILow 104 >= 100).
		gwCli.resp.GoodputGenerationTokensPerSecond = 110.0
		gwCli.resp.GoodputGenerationTokensPerSecondCILow = 104.0
		rec.updateRoleSLOStateOnPromotion(ctx, &liveMDF, md, &liveMDF.Spec.Roles[0], &md.Spec.Roles[0], rs, mkaDigest2, *curNow)
		assert.Equal(t, int32(0), rs.SLOState.ReopenAttempts, "SLO-met promotion must reset ReopenAttempts to 0")
		assert.Nil(t, rs.SLOState.LastReopenTime)

		// Also verify deferred post-promotion refresh resets ReopenAttempts when SLO is met
		// after warmup completes.
		nowMeta := meta.NewTime(*curNow)
		rs.SLOState.ReopenAttempts = 1
		rs.SLOState.LastReopenTime = &nowMeta
		rs.SLOState.PromotedGoodputBaseline.SampleCount = 0
		wait := rec.tryRefreshPostPromotionBaseline(ctx, &liveMDF, md, &liveMDF.Spec.Roles[0], &md.Spec.Roles[0], rs, *curNow)
		assert.Zero(t, wait)
		assert.Equal(t, int32(0), rs.SLOState.ReopenAttempts, "post-promotion refresh meeting SLO must reset ReopenAttempts to 0")
		assert.Nil(t, rs.SLOState.LastReopenTime)

		rs.Phase = workercore.ModelDeploymentForgerRolePhaseIdle
		rs.ActiveSandbox = nil
		require.NoError(t, cli.Status().Update(ctx, &liveMDF))

		// Subsequent probe observes SLOMet and holds with zero sandbox launch.
		*curNow = curNow.Add(90 * time.Second)
		runProbePass()

		require.NoError(t, cli.Get(ctx, req.NamespacedName, &liveMDF))
		rs = findForgerRoleStatus(&liveMDF, "decode")
		require.NotNil(t, rs)
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
		assert.Nil(t, rs.ActiveSandbox)
		assert.Equal(t, int32(0), rs.SLOState.ReopenAttempts)
		lastGen := rs.Generations[len(rs.Generations)-1]
		assert.Equal(t, workercore.ModelDeploymentForgerGenerationOutcomeSkipped, lastGen.Outcome)
		assert.Equal(t, workercore.ModelDeploymentForgerReasonSLOMet, lastGen.Reason)
	})
}

func TestReconcileRolePromoting_HonorsActiveCanaryHoldDeadlineWithoutPrematureRolloutTimeout(t *testing.T) {
	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	t0 := time.Date(2026, 12, 24, 6, 0, 0, 0, time.UTC)
	curNow := t0

	node0 := newForgerTestNode("node-0")
	mka := newNodeStoreKernelArtifact("qwen-decode-forger-decode-gen-1", "team-a", "a", "b", func(k *workercore.ModelKernelArtifact) {
		k.Spec.Compatibility.KernelKeys = []string{key1}
		k.Spec.Source.NodeStore.ForgerRef = workercore.ModelKernelArtifactForgerReference{
			Name: "qwen-decode-forger",
			UID:  "mdf-uid-hold-deadline",
		}
	})
	nms0 := &workercore.NodeModelStore{
		ObjectMeta: meta.ObjectMeta{Name: "node-0"},
		Spec:       workercore.NodeModelStoreSpec{PeerSyncEnabled: ptr.To(true)},
		Status: workercore.NodeModelStoreStatus{
			Models: []workercore.NodeModelStoreModel{{
				Digest: mka.Spec.Source.NodeStore.ManifestDigest,
				State:  workercore.NodeModelStoreModelStateReady,
			}},
		},
	}

	holdDeadline := meta.NewTime(t0.Add(540 * time.Second))
	slot := modelDeploymentReplacementSlot{
		Role:             "decode",
		Ordinal:          0,
		Phase:            modelDeploymentReplacementWaitingForAdmission,
		RequireReadiness: true,
		CanaryHold: &modelDeploymentCanaryHold{
			ArtifactName: mka.Name,
			Role:         "decode",
			HoldDeadline: &holdDeadline,
		},
	}
	rawSlots, err := json.Marshal(modelDeploymentReplacementSlots{"decode": slot})
	require.NoError(t, err)

	bindJSON, err := json.Marshal(workercore.ModelDeploymentForgerBinding{
		ForgerName: "qwen-decode-forger",
		ForgerUID:  "mdf-uid-hold-deadline",
		Term:       1,
	})
	require.NoError(t, err)
	decJSON, err := json.Marshal(workercore.ModelDeploymentForgerDecision{
		DecisionID:      "dec-hold-1",
		Term:            1,
		KernelArtifacts: map[string]string{"decode": mka.Name},
	})
	require.NoError(t, err)

	md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		d.UID = "md-uid-hold-deadline"
		d.Spec.Roles[0].Replicas = 1
		d.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: mka.Name}
		d.Annotations = map[string]string{
			workercore.ModelDeploymentForgerBindingAnnotationKey:  string(bindJSON),
			workercore.ModelDeploymentForgerDecisionAnnotationKey: string(decJSON),
			modelDeploymentReplacementSlotsAnnotation:             string(rawSlots),
		}
	})
	mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
		f.UID = "mdf-uid-hold-deadline"
		f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
		f.Spec.Rollout.FailureTimeoutSeconds = 300
		f.Spec.Rollout.SLOGate = &workercore.ModelDeploymentForgerSLOGateSpec{
			Enabled:                  true,
			ObservationWindowSeconds: 120,
			MinSamples:               30,
		}
		f.Status.Binding = &workercore.ModelDeploymentForgerBindingStatus{
			TargetUID:  string(md.UID),
			TargetName: md.Name,
			Term:       1,
		}
		f.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
			Name:                 "decode",
			Phase:                workercore.ModelDeploymentForgerRolePhasePromoting,
			ActiveGeneration:     1,
			ActiveKernelArtifact: mka.Name,
		}}
	})

	// Verify hardCap clamping for unbounded HoldDeadline values.
	unboundedDeadline := meta.NewTime(t0.Add(24 * time.Hour))
	mdHuge := md.DeepCopy()
	slotHuge := slot
	slotHuge.CanaryHold = &modelDeploymentCanaryHold{
		ArtifactName: mka.Name,
		Role:         "decode",
		HoldDeadline: &unboundedDeadline,
	}
	rawHuge, err := json.Marshal(modelDeploymentReplacementSlots{"decode": slotHuge})
	require.NoError(t, err)
	mdHuge.Annotations[modelDeploymentReplacementSlotsAnnotation] = string(rawHuge)
	clamped := effectivePromotionRolloutDeadline(mdf, mdHuge, "decode", mka.Name, 1, t0, time.Time{})
	// base=300s + budget=(120 + (3+2+1)*120)s = 300 + 840 = 1140s.
	assert.Equal(t, t0.Add(1140*time.Second).Unix(), clamped.Unix())

	cli := newForgerTestFakeClient(node0, nms0, mka, md, mdf)
	rec := &ModelDeploymentForgerReconciler{
		Client:        cli,
		APIReader:     cli,
		Recorder:      ctrlrecord.NewFakeRecorder(32),
		Now:           func() time.Time { return curNow },
		OperatorImage: "gpustack/gpustack-operator:test",
	}
	rec.rememberPromotion(mdf.UID, "decode", forgerPromotionAttempt{
		ArtifactName: mka.Name,
		StartedAt:    t0,
	})
	mdfReq := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}

	// Verify syncTargetForgerWindow honors HoldDeadline when it exceeds now + failTTL.
	curNow = t0.Add(100 * time.Second) // now + failTTL = t0 + 400s < HoldDeadline (t0 + 540s)
	var liveMD workercore.ModelDeployment
	require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(md), &liveMD))
	require.NoError(t, rec.syncTargetForgerWindow(context.Background(), mdf, &liveMD, curNow))
	win, hasWin := readForgerWindow(&liveMD)
	require.True(t, hasWin)
	assert.Equal(t, holdDeadline.Unix(), win.ExpiresAt.Unix(), "forger-window ExpiresAt must extend to cover active CanaryHold.HoldDeadline")

	// At t0 + 360s (> failureTimeout=300s, < HoldDeadline=540s): MUST stay Promoting!
	curNow = t0.Add(360 * time.Second)
	_, err = rec.Reconcile(context.Background(), mdfReq)
	require.NoError(t, err)

	var liveMDF workercore.ModelDeploymentForger
	require.NoError(t, cli.Get(context.Background(), mdfReq.NamespacedName, &liveMDF))
	rs := findForgerRoleStatus(&liveMDF, "decode")
	require.NotNil(t, rs)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhasePromoting, rs.Phase, "active CanaryHold deadline must prevent premature RolloutTimeout")

	require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(md), &liveMD))
	require.NotNil(t, liveMD.Spec.Roles[0].KernelArtifactRef)
	assert.Equal(t, mka.Name, liveMD.Spec.Roles[0].KernelArtifactRef.Name)

	// At t0 + 545s (>= HoldDeadline=540s): MUST trigger RolloutTimeout and roll back!
	curNow = t0.Add(545 * time.Second)
	_, err = rec.Reconcile(context.Background(), mdfReq)
	require.NoError(t, err)

	require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(md), &liveMD))
	assert.Nil(t, liveMD.Spec.Roles[0].KernelArtifactRef, "exceeding CanaryHold deadline must trigger RolloutTimeout rollback")
	var gotMKA workercore.ModelKernelArtifact
	require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(mka), &gotMKA))
	assert.True(t, gotMKA.Status.Quarantined)
	assert.Equal(t, workercore.ModelDeploymentForgerReasonRolloutTimeout, gotMKA.Status.QuarantineReason)

	t.Run("multi-replica post-CanaryHold rollout converges without premature RolloutTimeout", func(t *testing.T) {
		t2 := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
		now2 := t2

		nodeMulti := newForgerTestNode("node-0")
		mkaMulti := newNodeStoreKernelArtifact("qwen-decode-forger-decode-gen-2", "team-a", "c", "d", func(k *workercore.ModelKernelArtifact) {
			k.Spec.Compatibility.KernelKeys = []string{key1}
			k.Spec.Source.NodeStore.ForgerRef = workercore.ModelKernelArtifactForgerReference{
				Name: "qwen-decode-forger",
				UID:  "mdf-uid-hold-multi",
			}
		})
		nmsMulti := &workercore.NodeModelStore{
			ObjectMeta: meta.ObjectMeta{Name: "node-0"},
			Spec:       workercore.NodeModelStoreSpec{PeerSyncEnabled: ptr.To(true)},
			Status: workercore.NodeModelStoreStatus{
				Models: []workercore.NodeModelStoreModel{{
					Digest: mkaMulti.Spec.Source.NodeStore.ManifestDigest,
					State:  workercore.NodeModelStoreModelStateReady,
				}},
			},
		}

		bindMultiJSON, bErr := json.Marshal(workercore.ModelDeploymentForgerBinding{
			ForgerName: "qwen-decode-forger",
			ForgerUID:  "mdf-uid-hold-multi",
			Term:       1,
		})
		require.NoError(t, bErr)
		decMultiJSON, dErr := json.Marshal(workercore.ModelDeploymentForgerDecision{
			DecisionID:      "dec-hold-multi",
			Term:            1,
			KernelArtifacts: map[string]string{"decode": mkaMulti.Name},
		})
		require.NoError(t, dErr)

		mdMulti := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
			d.UID = "md-uid-hold-multi"
			d.Spec.Roles[0].Replicas = 2
			d.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: mkaMulti.Name}
			d.Annotations = map[string]string{
				workercore.ModelDeploymentForgerBindingAnnotationKey:  string(bindMultiJSON),
				workercore.ModelDeploymentForgerDecisionAnnotationKey: string(decMultiJSON),
			}
		})
		mdfMulti := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
			f.UID = "mdf-uid-hold-multi"
			f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
			f.Spec.Rollout.FailureTimeoutSeconds = 300
			f.Spec.Rollout.SLOGate = &workercore.ModelDeploymentForgerSLOGateSpec{
				Enabled:                  true,
				ObservationWindowSeconds: 120,
				MinSamples:               30,
			}
			f.Status.Binding = &workercore.ModelDeploymentForgerBindingStatus{
				TargetUID:  string(mdMulti.UID),
				TargetName: mdMulti.Name,
				Term:       1,
			}
			f.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
				Name:                 "decode",
				Phase:                workercore.ModelDeploymentForgerRolePhasePromoting,
				ActiveGeneration:     2,
				ActiveKernelArtifact: mkaMulti.Name,
			}}
		})

		cliMulti := newForgerTestFakeClient(nodeMulti, nmsMulti, mkaMulti, mdMulti, mdfMulti)
		sentinel := newMockSentinelServer(t, key1)
		sentinel.mu.Lock()
		sentinel.DefaultDispatchDigest = mkaMulti.Spec.Source.NodeStore.DispatchManifestDigest
		sentinel.DefaultLoadedKeys = []string{key1}
		sentinel.DefaultLoadError = ""
		sentinel.mu.Unlock()

		mdRec := &ModelDeploymentReconciler{
			Client:    cliMulti,
			APIReader: cliMulti,
			runtimeControlTarget: func(context.Context, *workercore.ModelDeployment, *workercore.ModelDeploymentRole, *core.Pod) (runtimecontrol.Target, error) {
				return runtimecontrol.Target{Scheme: "http", Host: sentinel.Host, Port: sentinel.Port}, nil
			},
		}
		mdReq := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdMulti)}
		_, rErr := mdRec.Reconcile(context.Background(), mdReq)
		require.NoError(t, rErr)

		var pods core.PodList
		require.NoError(t, cliMulti.List(context.Background(), &pods, ctrlcli.InNamespace(mdMulti.Namespace)))
		require.Len(t, pods.Items, 2)
		var pod0, pod1 *core.Pod
		for i := range pods.Items {
			ord, ok := modelDeploymentPodOrdinal(&pods.Items[i])
			require.True(t, ok)
			if ord == 0 {
				pod0 = pods.Items[i].DeepCopy()
			} else {
				pod1 = pods.Items[i].DeepCopy()
			}
		}
		require.NotNil(t, pod0)
		require.NotNil(t, pod1)

		// Slot 1 (ordinal 0) is Ready and mounts mkaMulti; Slot 2 (ordinal 1) is NOT ready yet.
		markServingPodReadyEligible(t, cliMulti, pod0, "node-0", sentinel.Host, sentinel.Port)
		require.NoError(t, cliMulti.Create(context.Background(), admit(composeReplicaGroup(mdMulti, "decode", 0, []*core.Pod{pod0}))))

		// First simulate Slot 1 having just written Verdict=Pass at t2 + 380s (> base failureTimeout=300s).
		var curMD workercore.ModelDeployment
		require.NoError(t, cliMulti.Get(context.Background(), mdReq.NamespacedName, &curMD))
		passHoldDeadline := meta.NewTime(t2.Add(540 * time.Second))
		slot1Pass := modelDeploymentReplacementSlot{
			Role:             "decode",
			Ordinal:          0,
			Phase:            modelDeploymentReplacementWaitingForAdmission,
			RequireReadiness: true,
			CanaryHold: &modelDeploymentCanaryHold{
				ArtifactName: mkaMulti.Name,
				Role:         "decode",
				HoldDeadline: &passHoldDeadline,
				Verdict:      modelDeploymentCanaryVerdictPass,
			},
		}
		rawPassSlots, mErr := json.Marshal(modelDeploymentReplacementSlots{"decode": slot1Pass})
		require.NoError(t, mErr)
		curMD.Annotations[modelDeploymentReplacementSlotsAnnotation] = string(rawPassSlots)
		require.NoError(t, cliMulti.Update(context.Background(), &curMD))

		probe := &stubProbeClient{
			runtimeConfigResp: &runtimecontrol.RuntimeConfigState{
				DispatchManifestDigest: mkaMulti.Spec.Source.NodeStore.DispatchManifestDigest,
				LoadedKernelKeys:       []string{key1},
			},
		}
		recMulti := &ModelDeploymentForgerReconciler{
			Client:      cliMulti,
			APIReader:   cliMulti,
			Recorder:    ctrlrecord.NewFakeRecorder(32),
			Now:         func() time.Time { return now2 },
			ProbeClient: probe,
			ResolveSentinelTarget: func(context.Context, *workercore.ModelDeployment, *workercore.ModelDeploymentRole, *core.Pod) (runtimecontrol.Target, error) {
				return runtimecontrol.Target{Scheme: "http", Host: sentinel.Host, Port: sentinel.Port}, nil
			},
		}
		recMulti.rememberPromotion(mdfMulti.UID, "decode", forgerPromotionAttempt{
			ArtifactName: mkaMulti.Name,
			StartedAt:    t2,
		})
		mdfMultiReq := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdfMulti)}

		// Step A: at t2 + 380s with Verdict=Pass still on Slot 1, must stay Promoting (no RolloutTimeout).
		now2 = t2.Add(380 * time.Second)
		_, rErr = recMulti.Reconcile(context.Background(), mdfMultiReq)
		require.NoError(t, rErr)
		var curMDF workercore.ModelDeploymentForger
		require.NoError(t, cliMulti.Get(context.Background(), mdfMultiReq.NamespacedName, &curMDF))
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhasePromoting, findForgerRoleStatus(&curMDF, "decode").Phase)

		// Step B: Slot 1 clears and Slot 2 (ordinal 1) opens with CanaryHold=nil at t2 + 420s (> base 300s).
		require.NoError(t, cliMulti.Get(context.Background(), mdReq.NamespacedName, &curMD))
		slot2Open := modelDeploymentReplacementSlot{
			Role:             "decode",
			Ordinal:          1,
			Phase:            modelDeploymentReplacementWaitingForAdmission,
			RequireReadiness: true,
			CanaryHold:       nil,
		}
		rawSlot2, mErr := json.Marshal(modelDeploymentReplacementSlots{"decode": slot2Open})
		require.NoError(t, mErr)
		curMD.Annotations[modelDeploymentReplacementSlotsAnnotation] = string(rawSlot2)
		require.NoError(t, cliMulti.Update(context.Background(), &curMD))

		now2 = t2.Add(420 * time.Second)
		_, rErr = recMulti.Reconcile(context.Background(), mdfMultiReq)
		require.NoError(t, rErr)
		require.NoError(t, cliMulti.Get(context.Background(), mdfMultiReq.NamespacedName, &curMDF))
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhasePromoting, findForgerRoleStatus(&curMDF, "decode").Phase,
			"Slot 2 rollout after Slot 1 CanaryHold pass must not snap back to promotedAt + failureTimeoutSeconds")

		// Step C: Slot 2 finishes rollout (Pod 1 Ready + admitted, slot cleared, md status updated) at t2 + 460s -> converges to Idle/Promoted!
		markServingPodReadyEligible(t, cliMulti, pod1, "node-0", sentinel.Host, sentinel.Port)
		require.NoError(t, cliMulti.Create(context.Background(), admit(composeReplicaGroup(mdMulti, "decode", 1, []*core.Pod{pod1}))))
		require.NoError(t, cliMulti.Get(context.Background(), mdReq.NamespacedName, &curMD))
		delete(curMD.Annotations, modelDeploymentReplacementSlotsAnnotation)
		require.NoError(t, cliMulti.Update(context.Background(), &curMD))
		_, rErr = mdRec.Reconcile(context.Background(), mdReq)
		require.NoError(t, rErr)

		now2 = t2.Add(460 * time.Second)
		_, rErr = recMulti.Reconcile(context.Background(), mdfMultiReq)
		require.NoError(t, rErr)
		require.NoError(t, cliMulti.Get(context.Background(), mdfMultiReq.NamespacedName, &curMDF))
		rsFinal := findForgerRoleStatus(&curMDF, "decode")
		require.NotNil(t, rsFinal)
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rsFinal.Phase)
		require.Len(t, rsFinal.Generations, 1)
		assert.Equal(t, workercore.ModelDeploymentForgerGenerationOutcomePromoted, rsFinal.Generations[0].Outcome)
	})
}

func TestSyncTargetForgerWindow_IgnoresStaleCanaryHoldArtifactName(t *testing.T) {
	t0 := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)
	now := t0.Add(100 * time.Second)
	holdDeadline := meta.NewTime(t0.Add(540 * time.Second))

	mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
		f.UID = "mdf-uid-stale-win"
		f.Spec.Rollout.FailureTimeoutSeconds = 300
		f.Spec.Rollout.SLOGate = &workercore.ModelDeploymentForgerSLOGateSpec{
			Enabled:                  true,
			ObservationWindowSeconds: 120,
		}
		f.Status.Binding = &workercore.ModelDeploymentForgerBindingStatus{
			TargetUID:  "md-uid-stale-win",
			TargetName: "qwen",
			Term:       1,
		}
		f.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
			Name:                 "decode",
			Phase:                workercore.ModelDeploymentForgerRolePhasePromoting,
			ActiveGeneration:     2,
			ActiveKernelArtifact: "qwen-decode-forger-decode-gen-2",
		}}
	})

	// Stale CanaryHold belonging to gen-1 MUST NOT extend ExpiresAt past now + failTTL (t0 + 400s).
	staleSlot := modelDeploymentReplacementSlot{
		Role:             "decode",
		Ordinal:          0,
		Phase:            modelDeploymentReplacementWaitingForAdmission,
		RequireReadiness: true,
		CanaryHold: &modelDeploymentCanaryHold{
			ArtifactName: "qwen-decode-forger-decode-gen-1",
			Role:         "decode",
			HoldDeadline: &holdDeadline,
		},
	}
	rawStale, err := json.Marshal(modelDeploymentReplacementSlots{"decode": staleSlot})
	require.NoError(t, err)
	md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		d.UID = "md-uid-stale-win"
		d.Annotations = map[string]string{
			modelDeploymentReplacementSlotsAnnotation: string(rawStale),
		}
	})

	cli := newForgerTestFakeClient(md, mdf)
	rec := &ModelDeploymentForgerReconciler{Client: cli, APIReader: cli}
	require.NoError(t, rec.syncTargetForgerWindow(context.Background(), mdf, md, now))
	win, hasWin := readForgerWindow(md)
	require.True(t, hasWin)
	assert.Equal(t, now.Add(300*time.Second).Unix(), win.ExpiresAt.Unix(),
		"stale CanaryHold for a previous artifact must not extend forger-window ExpiresAt")

	// Matching CanaryHold with Verdict=Pass MUST extend ExpiresAt up to HoldDeadline.
	passSlot := staleSlot
	passSlot.CanaryHold = &modelDeploymentCanaryHold{
		ArtifactName: "qwen-decode-forger-decode-gen-2",
		Role:         "decode",
		HoldDeadline: &holdDeadline,
		Verdict:      modelDeploymentCanaryVerdictPass,
	}
	rawPass, err := json.Marshal(modelDeploymentReplacementSlots{"decode": passSlot})
	require.NoError(t, err)
	var liveMD workercore.ModelDeployment
	require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(md), &liveMD))
	delete(liveMD.Annotations, workercore.ModelDeploymentForgerWindowAnnotationKey)
	liveMD.Annotations[modelDeploymentReplacementSlotsAnnotation] = string(rawPass)
	require.NoError(t, cli.Update(context.Background(), &liveMD))

	require.NoError(t, rec.syncTargetForgerWindow(context.Background(), mdf, &liveMD, now))
	win2, hasWin2 := readForgerWindow(&liveMD)
	require.True(t, hasWin2)
	assert.Equal(t, holdDeadline.Unix(), win2.ExpiresAt.Unix(),
		"matching CanaryHold with Verdict=Pass must preserve HoldDeadline extension")
}

func TestModelDeploymentForger_MoEFusedBlockFallbackClauseRoundTrip(t *testing.T) {
	nvidiaKey := "vllm/0.19/nvidia/sm_90a/moe_fused_block/289038ca00000001"
	amdKey := "sglang/0.4/amd/gfx942/moe_fused_block/289038ca00000002"
	rmsKey := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	fp := "0123456789abcdef"

	cases := []struct {
		name     string
		message  string
		wantOK   bool
		wantFP   string
		wantKeys []string
	}{
		{
			name:     "standalone clause with multi-vendor engines",
			message:  forgerMoEFusedBlockFallbackClause(fp, []string{amdKey, nvidiaKey, amdKey, rmsKey}) + " forge-runner exited with code 1: no winner",
			wantOK:   true,
			wantFP:   fp,
			wantKeys: []string{amdKey, nvidiaKey},
		},
		{
			name:     "preceded by forgeState clause",
			message:  "[forgeState=ForgeStatePublished artifact=sa-1] " + forgerMoEFusedBlockFallbackClause(fp, []string{nvidiaKey}) + " forge-runner exited with code 1: no winner",
			wantOK:   true,
			wantFP:   fp,
			wantKeys: []string{nvidiaKey},
		},
		{
			name:    "spoofed clause in trailing runner stderr is ignored",
			message: "forge-runner exited with code 1: " + forgerMoEFusedBlockFallbackClause(fp, []string{nvidiaKey}),
			wantOK:  false,
		},
		{
			name:    "malformed fingerprint length is rejected",
			message: "[moeFusedBlockFallback=shortfp keys=" + nvidiaKey + "] forge-runner exited with code 1",
			wantOK:  false,
		},
		{
			name:    "uppercase hex fingerprint is rejected",
			message: "[moeFusedBlockFallback=0123456789ABCDEF keys=" + nvidiaKey + "] forge-runner exited with code 1",
			wantOK:  false,
		},
		{
			name:    "non-hex fingerprint is rejected",
			message: "[moeFusedBlockFallback=0123456789abcdgz keys=" + nvidiaKey + "] forge-runner exited with code 1",
			wantOK:  false,
		},
		{
			name:    "non-moe_fused_block keys are rejected",
			message: "[moeFusedBlockFallback=" + fp + " keys=" + rmsKey + "] forge-runner exited with code 1",
			wantOK:  false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotFP, gotKeys, ok := parseForgerMoEFusedBlockFallbackClause(tc.message)
			assert.Equal(t, tc.wantOK, ok)
			if tc.wantOK {
				assert.Equal(t, tc.wantFP, gotFP)
				assert.Equal(t, tc.wantKeys, gotKeys)
			}
		})
	}
}

func TestModelDeploymentForger_MoEFusedBlockRunnerNoKernelFallback(t *testing.T) {
	moeKey := "vllm/0.19/nvidia/sm_90a/moe_fused_block/289038ca00000001"
	moeGemmKey := buildTestKernelKey(t, modelkernelkey.OpFamilyMoEGroupedGEMM, 4096)
	moePermKey := buildTestKernelKey(t, modelkernelkey.OpFamilyMoEPermuteUnpermute, 4096)
	rmsKey := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)

	allBottlenecks := func() []runtimecontrol.ProbeBottleneck {
		return []runtimecontrol.ProbeBottleneck{
			{
				LocalKernelKey:      moeKey,
				OpFamily:            modelkernelkey.OpFamilyMoEFusedBlock,
				GPUTimeUs:           4800.0,
				GPUTimeSharePercent: 48.0,
				CallCount:           32,
			},
			{
				LocalKernelKey:      moeGemmKey,
				OpFamily:            modelkernelkey.OpFamilyMoEGroupedGEMM,
				GPUTimeUs:           3000.0,
				GPUTimeSharePercent: 30.0,
				CallCount:           32,
			},
			{
				LocalKernelKey:      moePermKey,
				OpFamily:            modelkernelkey.OpFamilyMoEPermuteUnpermute,
				GPUTimeUs:           1800.0,
				GPUTimeSharePercent: 18.0,
				CallCount:           32,
			},
			{
				LocalKernelKey:      rmsKey,
				OpFamily:            modelkernelkey.OpFamilyRMSNorm,
				GPUTimeUs:           200.0,
				GPUTimeSharePercent: 2.0,
				CallCount:           32,
			},
		}
	}

	buildProbePayload := func(bottlenecks []runtimecontrol.ProbeBottleneck) *runtimecontrol.ProbePayload {
		return &runtimecontrol.ProbePayload{
			Bottlenecks: bottlenecks,
			Capabilities: &runtimecontrol.ProbeCapabilities{
				OpHooks: map[string]string{
					modelkernelkey.OpFamilyMoEFusedBlock:       "serving_hooked",
					modelkernelkey.OpFamilyMoEGroupedGEMM:      "serving_hooked",
					modelkernelkey.OpFamilyMoEPermuteUnpermute: "serving_hooked",
					modelkernelkey.OpFamilyRMSNorm:             "serving_hooked",
				},
			},
		}
	}

	type fixture struct {
		cli     ctrlcli.Client
		rec     *ModelDeploymentForgerReconciler
		probe   *stubProbeClient
		mdf     *workercore.ModelDeploymentForger
		md      *workercore.ModelDeployment
		req     ctrl.Request
		now     *time.Time
		newRec  func() *ModelDeploymentForgerReconciler
		readReq func(cmName string) modelforger.ForgeRequest
		failGen func(podName string)
	}

	newFixture := func(t *testing.T, bottlenecks []runtimecontrol.ProbeBottleneck) *fixture {
		t.Helper()
		curNow := time.Date(2026, 12, 27, 10, 0, 0, 0, time.UTC)
		node0 := newForgerTestNode("node-0")
		md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
			d.Spec.Roles[0].Replicas = 1
		})
		mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
			f.UID = "mdf-uid-moe-fallback"
			f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
			f.Spec.Mode = workercore.ModelDeploymentForgerModeShadow
			f.Spec.Probe.MinActiveRequests = ptr.To[int32](0)
			f.Spec.Probe.CooldownSeconds = 90
			f.Spec.Sandbox.RunnerMode = workercore.ModelDeploymentForgerRunnerModeExternal
			f.Spec.Sandbox.Runner = &workercore.ModelDeploymentForgerSandboxRunner{
				Image: "registry.local/forge-runner:v1",
			}
		})
		leaderPod := &core.Pod{
			ObjectMeta: meta.ObjectMeta{
				Namespace: md.Namespace,
				Name:      "qwen-pd-decode-0",
				UID:       "leader-moe-fallback-uid",
				Labels: map[string]string{
					modelDeploymentLabelKeyName:        modelDeploymentLabelValueName,
					modelDeploymentLabelKeyInstance:    md.Name,
					modelDeploymentLabelKeyComponent:   "decode",
					modelDeploymentReplicaOrdinalLabel: "0",
				},
			},
			Spec: core.PodSpec{NodeName: "node-0", Containers: []core.Container{{Name: modelDeploymentMainContainerName}}},
		}
		cli := newForgerTestFakeClient(node0, md, mdf, leaderPod)
		markServingPodReadyEligible(t, cli, leaderPod, "node-0", "10.0.0.10", 8000)

		probe := &stubProbeClient{
			readyResp: &runtimecontrol.ReadyResponse{Ready: true, BootID: "b1"},
			startResp: &runtimecontrol.ProbeResponse{
				State:   runtimecontrol.ProbeStateCompleted,
				BootID:  "b1",
				Payload: buildProbePayload(bottlenecks),
			},
		}
		makeRec := func() *ModelDeploymentForgerReconciler {
			return &ModelDeploymentForgerReconciler{
				Client:        cli,
				APIReader:     cli,
				Recorder:      ctrlrecord.NewFakeRecorder(32),
				Now:           func() time.Time { return curNow },
				OperatorImage: "gpustack/gpustack-operator:test",
				ProbeClient:   probe,
			}
		}
		req := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}
		fx := &fixture{
			cli:    cli,
			rec:    makeRec(),
			probe:  probe,
			mdf:    mdf,
			md:     md,
			req:    req,
			now:    &curNow,
			newRec: makeRec,
		}
		fx.readReq = func(cmName string) modelforger.ForgeRequest {
			t.Helper()
			var cm core.ConfigMap
			require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKey{Namespace: md.Namespace, Name: cmName}, &cm))
			var freq modelforger.ForgeRequest
			require.NoError(t, json.Unmarshal([]byte(cm.Data[modelforger.ForgeRequestFileName]), &freq))
			return freq
		}
		fx.failGen = func(podName string) {
			t.Helper()
			sbKey := types.NamespacedName{Namespace: md.Namespace, Name: podName}
			var sbPod core.Pod
			require.NoError(t, cli.Get(context.Background(), sbKey, &sbPod))
			sbPod.Spec.NodeName = "node-0"
			require.NoError(t, cli.Update(context.Background(), &sbPod))
			require.NoError(t, cli.Get(context.Background(), sbKey, &sbPod))
			sbPod.Status.Phase = core.PodFailed
			sbPod.Status.InitContainerStatuses = []core.ContainerStatus{{
				Name: modelforger.RunnerContainerName,
				State: core.ContainerState{Terminated: &core.ContainerStateTerminated{
					ExitCode: 1,
					Message:  "BUDGET_EXHAUSTED_NO_WINNER: evaluations=3 minSpeedupRatio=1.05",
				}},
			}}
			require.NoError(t, cli.Status().Update(context.Background(), &sbPod))
		}
		return fx
	}

	runGen1RunnerNoKernel := func(t *testing.T, fx *fixture) workercore.ModelDeploymentForger {
		t.Helper()
		_, err := fx.rec.Reconcile(context.Background(), fx.req)
		require.NoError(t, err)

		var live workercore.ModelDeploymentForger
		require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
		rs := findForgerRoleStatus(&live, "decode")
		require.NotNil(t, rs)
		require.NotNil(t, rs.ActiveSandbox)
		assert.Equal(t, int64(1), rs.ActiveGeneration)

		freq1 := fx.readReq(rs.ActiveSandbox.ConfigMapName)
		assert.Contains(t, freq1.TargetKernelKeys, moeKey)
		assert.NotContains(t, freq1.TargetKernelKeys, moeGemmKey, "Gen 1 must suppress moe_grouped_gemm while moe_fused_block is selected")
		assert.NotContains(t, freq1.TargetKernelKeys, moePermKey, "Gen 1 must suppress moe_permute_unpermute while moe_fused_block is selected")

		fx.failGen(rs.ActiveSandbox.PodName)
		_, err = fx.rec.Reconcile(context.Background(), fx.req)
		require.NoError(t, err)

		require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
		rs = findForgerRoleStatus(&live, "decode")
		require.NotNil(t, rs)
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
		assert.Nil(t, rs.ActiveSandbox)
		require.Len(t, rs.Generations, 1)
		assert.Equal(t, workercore.ModelDeploymentForgerGenerationOutcomeSkipped, rs.Generations[0].Outcome)
		assert.Equal(t, forgerReasonRunnerNoKernel, rs.Generations[0].Reason)
		return live
	}

	t.Run("RunnerNoKernel on moe_fused_block unlocks constituents on next probe", func(t *testing.T) {
		fx := newFixture(t, allBottlenecks())
		live := runGen1RunnerNoKernel(t, fx)
		rs := findForgerRoleStatus(&live, "decode")
		fp := fx.rec.forgerRunnerFingerprintWithKnowledgePacks(context.Background(), &live)
		gotFP, gotKeys, ok := parseForgerMoEFusedBlockFallbackClause(rs.Generations[0].Message)
		require.True(t, ok, "RunnerNoKernel generation message must persist fallback clause: %q", rs.Generations[0].Message)
		assert.Equal(t, fp, gotFP)
		assert.Equal(t, []string{moeKey}, gotKeys)
		assert.Contains(t, rs.Generations[0].Message, "forge-runner exited with code 1: BUDGET_EXHAUSTED_NO_WINNER")

		*fx.now = fx.now.Add(120 * time.Second)
		_, err := fx.rec.Reconcile(context.Background(), fx.req)
		require.NoError(t, err)

		require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
		rs = findForgerRoleStatus(&live, "decode")
		require.NotNil(t, rs)
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseForging, rs.Phase)
		assert.Equal(t, int64(2), rs.ActiveGeneration)
		require.NotNil(t, rs.ActiveSandbox)

		freq2 := fx.readReq(rs.ActiveSandbox.ConfigMapName)
		assert.NotContains(t, freq2.TargetKernelKeys, moeKey, "stalled moe_fused_block must be excluded when constituents are unlocked")
		assert.Contains(t, freq2.TargetKernelKeys, moeGemmKey, "constituent moe_grouped_gemm must be unlocked")
		assert.Contains(t, freq2.TargetKernelKeys, moePermKey, "constituent moe_permute_unpermute must be unlocked")
	})

	t.Run("restart recovery reads persisted clause from latest generation", func(t *testing.T) {
		fx := newFixture(t, allBottlenecks())
		_ = runGen1RunnerNoKernel(t, fx)

		// Fresh reconciler simulates an operator pod restart with empty in-memory maps.
		restartedRec := fx.newRec()
		*fx.now = fx.now.Add(120 * time.Second)
		_, err := restartedRec.Reconcile(context.Background(), fx.req)
		require.NoError(t, err)

		var live workercore.ModelDeploymentForger
		require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
		rs := findForgerRoleStatus(&live, "decode")
		require.NotNil(t, rs)
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseForging, rs.Phase)
		require.NotNil(t, rs.ActiveSandbox)

		freq2 := fx.readReq(rs.ActiveSandbox.ConfigMapName)
		assert.NotContains(t, freq2.TargetKernelKeys, moeKey)
		assert.Contains(t, freq2.TargetKernelKeys, moeGemmKey)
		assert.Contains(t, freq2.TargetKernelKeys, moePermKey)
	})

	t.Run("runner fingerprint change re-enables moe_fused_block and suppresses constituents", func(t *testing.T) {
		fx := newFixture(t, allBottlenecks())
		live := runGen1RunnerNoKernel(t, fx)
		oldFP := fx.rec.forgerRunnerFingerprintWithKnowledgePacks(context.Background(), &live)
		require.Equal(t, []string{moeKey}, fx.rec.loadStalledMoEFusedBlockKeys(live.UID, "decode", oldFP))

		live.Spec.Sandbox.Runner.Image = "registry.local/forge-runner:v2"
		require.NoError(t, fx.cli.Update(context.Background(), &live))

		*fx.now = fx.now.Add(120 * time.Second)
		_, err := fx.rec.Reconcile(context.Background(), fx.req)
		require.NoError(t, err)

		require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
		rs := findForgerRoleStatus(&live, "decode")
		require.NotNil(t, rs)
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseForging, rs.Phase)
		require.NotNil(t, rs.ActiveSandbox)

		freq2 := fx.readReq(rs.ActiveSandbox.ConfigMapName)
		assert.Contains(t, freq2.TargetKernelKeys, moeKey, "new runner fingerprint must give moe_fused_block a fresh attempt")
		assert.NotContains(t, freq2.TargetKernelKeys, moeGemmKey)
		assert.NotContains(t, freq2.TargetKernelKeys, moePermKey)
		assert.Empty(t, fx.rec.loadStalledMoEFusedBlockKeys(live.UID, "decode", oldFP), "stale in-memory entry must be cleared on fingerprint mismatch")
	})

	t.Run("no constituents in eligible preserves stalled moe_fused_block", func(t *testing.T) {
		fx := newFixture(t, []runtimecontrol.ProbeBottleneck{
			{
				LocalKernelKey:      moeKey,
				OpFamily:            modelkernelkey.OpFamilyMoEFusedBlock,
				GPUTimeUs:           4800.0,
				GPUTimeSharePercent: 48.0,
				CallCount:           32,
			},
		})
		_ = runGen1RunnerNoKernel(t, fx)

		*fx.now = fx.now.Add(120 * time.Second)
		_, err := fx.rec.Reconcile(context.Background(), fx.req)
		require.NoError(t, err)

		var live workercore.ModelDeploymentForger
		require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
		rs := findForgerRoleStatus(&live, "decode")
		require.NotNil(t, rs)
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseForging, rs.Phase)
		require.NotNil(t, rs.ActiveSandbox)

		freq2 := fx.readReq(rs.ActiveSandbox.ConfigMapName)
		assert.Equal(t, []string{moeKey}, freq2.TargetKernelKeys, "stalled moe_fused_block must not be dropped when no constituents are eligible")
	})

	t.Run("promotion clears stalled moe_fused_block fallback state", func(t *testing.T) {
		fx := newFixture(t, allBottlenecks())
		live := runGen1RunnerNoKernel(t, fx)
		fp := fx.rec.forgerRunnerFingerprintWithKnowledgePacks(context.Background(), &live)
		require.Equal(t, []string{moeKey}, fx.rec.loadStalledMoEFusedBlockKeys(live.UID, "decode", fp))

		// Promote a generation for the role (e.g. after a subsequent generation succeeds),
		// clearing both in-memory stalled state and the latest RunnerNoKernel generation record.
		rs := findForgerRoleStatus(&live, "decode")
		require.NotNil(t, rs)
		finMeta := meta.NewTime(*fx.now)
		fx.rec.commitGenerationOutcome(&live, rs, workercore.ModelDeploymentForgerGenerationStatus{
			Generation: 2,
			Outcome:    workercore.ModelDeploymentForgerGenerationOutcomePromoted,
			Reason:     "ShadowPublished",
			Message:    "verified kernel artifact published in Shadow mode without mutating target deployment",
			FinishedAt: &finMeta,
		})
		assert.Empty(t, fx.rec.loadStalledMoEFusedBlockKeys(live.UID, "decode", fp), "promotion must clear in-memory stalled moe_fused_block state")

		rs.ActiveGeneration = 2
		rs.Phase = workercore.ModelDeploymentForgerRolePhaseIdle
		require.NoError(t, fx.cli.Status().Update(context.Background(), &live))

		*fx.now = fx.now.Add(120 * time.Second)
		_, err := fx.rec.Reconcile(context.Background(), fx.req)
		require.NoError(t, err)

		require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
		rs = findForgerRoleStatus(&live, "decode")
		require.NotNil(t, rs)
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseForging, rs.Phase)
		require.NotNil(t, rs.ActiveSandbox)

		freq3 := fx.readReq(rs.ActiveSandbox.ConfigMapName)
		assert.Contains(t, freq3.TargetKernelKeys, moeKey, "after promotion clears fallback state, moe_fused_block is re-evaluated cleanly")
		assert.NotContains(t, freq3.TargetKernelKeys, moeGemmKey)
		assert.NotContains(t, freq3.TargetKernelKeys, moePermKey)
	})

	t.Run("consecutive RunnerNoKernel on constituents preserves stalled moe_fused_block keys in-process and across restart", func(t *testing.T) {
		cases := []struct {
			name               string
			restartBeforeGen2E bool
			restartAfterGen2   bool
		}{
			{name: "in-process"},
			{name: "restart-after-gen2", restartAfterGen2: true},
			{name: "restart-during-gen2", restartBeforeGen2E: true, restartAfterGen2: true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				fx := newFixture(t, allBottlenecks())
				live := runGen1RunnerNoKernel(t, fx)
				fp := fx.rec.forgerRunnerFingerprintWithKnowledgePacks(context.Background(), &live)

				// Gen 2 targets unlocked constituents.
				*fx.now = fx.now.Add(120 * time.Second)
				_, err := fx.rec.Reconcile(context.Background(), fx.req)
				require.NoError(t, err)

				require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
				rs := findForgerRoleStatus(&live, "decode")
				require.NotNil(t, rs)
				require.NotNil(t, rs.ActiveSandbox)
				assert.Equal(t, int64(2), rs.ActiveGeneration)
				freq2 := fx.readReq(rs.ActiveSandbox.ConfigMapName)
				assert.NotContains(t, freq2.TargetKernelKeys, moeKey)
				assert.Contains(t, freq2.TargetKernelKeys, moeGemmKey)
				assert.Contains(t, freq2.TargetKernelKeys, moePermKey)

				// Gen 2 exits with RunnerNoKernel (constituents only, no moe_fused_block targeted).
				fx.failGen(rs.ActiveSandbox.PodName)
				gen2ExitRec := fx.rec
				if tc.restartBeforeGen2E {
					gen2ExitRec = fx.newRec()
				}
				_, err = gen2ExitRec.Reconcile(context.Background(), fx.req)
				require.NoError(t, err)

				require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
				rs = findForgerRoleStatus(&live, "decode")
				require.NotNil(t, rs)
				require.Len(t, rs.Generations, 1)
				assert.Equal(t, forgerReasonRunnerNoKernel, rs.Generations[0].Reason)
				gotFP, gotKeys, hasClause := parseForgerMoEFusedBlockFallbackClause(rs.Generations[0].Message)
				require.True(t, hasClause, "constituent-only RunnerNoKernel must carry forward previously stalled moe_fused_block fallback clause: %q", rs.Generations[0].Message)
				assert.Equal(t, fp, gotFP)
				assert.Equal(t, []string{moeKey}, gotKeys)
				assert.Equal(t, 1, strings.Count(rs.Generations[0].Message, forgerMoEFusedBlockFallbackClausePrefix),
					"replaceGenerationClauseByPrefix must emit at most one fallback clause")
				assert.Equal(t, []string{moeKey}, gen2ExitRec.loadStalledMoEFusedBlockKeys(live.UID, "decode", fp),
					"in-memory stalled state must stay isomorphic with rs.Generations[0]")

				// Gen 3 stays on constituents instead of bouncing back to stalled moe_fused_block.
				activeRec := gen2ExitRec
				if tc.restartAfterGen2 {
					activeRec = fx.newRec()
				}
				*fx.now = fx.now.Add(120 * time.Second)
				_, err = activeRec.Reconcile(context.Background(), fx.req)
				require.NoError(t, err)

				require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
				rs = findForgerRoleStatus(&live, "decode")
				require.NotNil(t, rs)
				require.NotNil(t, rs.ActiveSandbox)
				assert.Equal(t, int64(3), rs.ActiveGeneration)
				freq3 := fx.readReq(rs.ActiveSandbox.ConfigMapName)
				assert.NotContains(t, freq3.TargetKernelKeys, moeKey, "Gen 3 must not bounce back to stalled moe_fused_block")
				assert.Contains(t, freq3.TargetKernelKeys, moeGemmKey)
				assert.Contains(t, freq3.TargetKernelKeys, moePermKey)
			})
		}
	})

	t.Run("transient knowledge-pack ModelArtifact error during constituent RunnerNoKernel requeues without cleanup", func(t *testing.T) {
		fx := newFixture(t, allBottlenecks())
		kpArtifact := &workercore.ModelArtifact{
			ObjectMeta: meta.ObjectMeta{
				Namespace: fx.md.Namespace,
				Name:      "kp-pack-constituent",
				UID:       "ma-uid-kp-constituent",
			},
			Spec: workercore.ModelArtifactSpec{
				Source: workercore.ModelArtifactSource{
					HuggingFace: &workercore.ModelArtifactHubSource{
						Repository: "org/moe-kernel-kb",
						Revision:   strings.Repeat("b", 40),
					},
				},
			},
		}
		require.NoError(t, fx.cli.Create(context.Background(), kpArtifact))
		kpArtifact.Status = workercore.ModelArtifactStatus{
			Resolved: &workercore.ModelArtifactResolved{
				ManifestDigest: "sha256:" + strings.Repeat("d", 64),
				ResolvedTime:   meta.NewTime(*fx.now),
			},
			Nodes: &workercore.ModelArtifactNodes{Ready: 1},
		}
		ModelArtifactConditionResolved.True(kpArtifact, "Resolved", "resolved")
		require.NoError(t, fx.cli.Status().Update(context.Background(), kpArtifact))

		var live workercore.ModelDeploymentForger
		require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
		live.Spec.Sandbox.KnowledgePacks = []workercore.ModelDeploymentForgerKnowledgePack{{
			Name: "pack-1",
			Source: workercore.ModelDeploymentForgerKnowledgePackSource{
				ArtifactRef: &workercore.ModelDeploymentForgerKnowledgePackArtifactRef{Name: kpArtifact.Name},
			},
		}}
		require.NoError(t, fx.cli.Update(context.Background(), &live))

		live = runGen1RunnerNoKernel(t, fx)
		goodFP, fpErr := fx.rec.tryForgerRunnerFingerprintWithKnowledgePacks(context.Background(), &live)
		require.NoError(t, fpErr)

		// Launch Gen 2 targeting constituents only.
		*fx.now = fx.now.Add(120 * time.Second)
		_, err := fx.rec.Reconcile(context.Background(), fx.req)
		require.NoError(t, err)

		require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
		rs := findForgerRoleStatus(&live, "decode")
		require.NotNil(t, rs)
		require.NotNil(t, rs.ActiveSandbox)
		podName := rs.ActiveSandbox.PodName
		cmName := rs.ActiveSandbox.ConfigMapName
		freq2 := fx.readReq(cmName)
		require.NotContains(t, freq2.TargetKernelKeys, moeKey)
		fx.failGen(podName)

		transientErr := errors.New("modelartifact apiserver temporary unavailable")
		var failMAGet atomic.Bool
		failMAGet.Store(true)
		errCli := interceptor.NewClient(fx.cli.(ctrlcli.WithWatch), interceptor.Funcs{
			Get: func(ctx context.Context, c ctrlcli.WithWatch, key ctrlcli.ObjectKey, obj ctrlcli.Object, opts ...ctrlcli.GetOption) error {
				if _, isMA := obj.(*workercore.ModelArtifact); isMA && key.Name == kpArtifact.Name && failMAGet.Load() {
					return transientErr
				}
				return c.Get(ctx, key, obj, opts...)
			},
		})
		fx.rec.Client = errCli
		fx.rec.APIReader = errCli

		_, err = fx.rec.Reconcile(context.Background(), fx.req)
		require.ErrorIs(t, err, transientErr)
		require.NoError(t, fx.cli.Get(context.Background(), ctrlcli.ObjectKey{Namespace: fx.md.Namespace, Name: cmName}, &core.ConfigMap{}),
			"transient runner fingerprint error must not delete sandbox ConfigMap")
		require.NoError(t, fx.cli.Get(context.Background(), ctrlcli.ObjectKey{Namespace: fx.md.Namespace, Name: podName}, &core.Pod{}),
			"transient runner fingerprint error must not delete sandbox Pod")
		require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
		rs = findForgerRoleStatus(&live, "decode")
		require.NotNil(t, rs)
		assert.NotNil(t, rs.ActiveSandbox)

		// Once transient error clears, retry preserves stalled moeKey and cleans up.
		failMAGet.Store(false)
		_, err = fx.rec.Reconcile(context.Background(), fx.req)
		require.NoError(t, err)
		require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
		rs = findForgerRoleStatus(&live, "decode")
		require.NotNil(t, rs)
		assert.Nil(t, rs.ActiveSandbox)
		require.Len(t, rs.Generations, 1)
		gotFP, gotKeys, hasClause := parseForgerMoEFusedBlockFallbackClause(rs.Generations[0].Message)
		require.True(t, hasClause)
		assert.Equal(t, goodFP, gotFP)
		assert.Equal(t, []string{moeKey}, gotKeys)
	})

	t.Run("interposed SLOMet preserves stalled moe_fused_block keys across restart and clears on promotion or fingerprint change", func(t *testing.T) {
		cases := []struct {
			name                string
			restartBeforeSLOMet bool
			restartAfterSLOMet  bool
		}{
			{name: "in-memory"},
			{name: "restart-after-SLOMet", restartAfterSLOMet: true},
			{name: "restart-before-SLOMet", restartBeforeSLOMet: true, restartAfterSLOMet: true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				fx := newFixture(t, allBottlenecks())
				gwCli := &staticGoodputClient{
					resp: &runtimecontrol.GoodputWindowResponse{
						BootID:                                "b1",
						WindowSeconds:                         60,
						TotalCompleted:                        40,
						NGood:                                 40,
						GoodputRequestsPerSecond:              0.8,
						GoodputGenerationTokensPerSecond:      80.0,
						GoodputGenerationTokensPerSecondCILow: 75.0,
						TTFTMilliseconds:                      200.0,
						TTFTMillisecondsCIHigh:                220.0,
						ITLMilliseconds:                       20.0,
						ITLMillisecondsCIHigh:                 24.0,
						ErrorRate:                             0.0,
						ErrorCIHigh:                           0.01,
					},
				}
				fx.rec.GoodputClient = gwCli
				origNewRec := fx.newRec
				fx.newRec = func() *ModelDeploymentForgerReconciler {
					rec := origNewRec()
					rec.GoodputClient = gwCli
					return rec
				}

				// Configure an explicit throughput SLO so SLOMet skip can interpose between deficit windows.
				var live workercore.ModelDeploymentForger
				require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
				live.Spec.Roles[0].SLO = &workercore.ModelDeploymentForgerRoleSLOSpec{
					Scope:                           workercore.ModelDeploymentForgerSLOScopeRole,
					Metric:                          workercore.ModelDeploymentForgerSLOMetricGoodput,
					WindowSeconds:                   60,
					TargetGenerationTokensPerSecond: ptr.To(resource.MustParse("100")),
				}
				require.NoError(t, fx.cli.Update(context.Background(), &live))

				// Advance clock past leader pod Goodput warmup window so Goodput is steady.
				*fx.now = fx.now.Add(120 * time.Second)

				// First deficit window defers initial forging (1/2); second deficit window launches Gen 1 on moe_fused_block.
				_, err := fx.rec.Reconcile(context.Background(), fx.req)
				require.NoError(t, err)
				*fx.now = fx.now.Add(120 * time.Second)
				live = runGen1RunnerNoKernel(t, fx)
				fp := fx.rec.forgerRunnerFingerprintWithKnowledgePacks(context.Background(), &live)
				require.Equal(t, []string{moeKey}, fx.rec.loadStalledMoEFusedBlockKeys(live.UID, "decode", fp))

				// Interposed SLOMet window (serving temporarily satisfies SLO target).
				gwCli.resp.GoodputGenerationTokensPerSecond = 115.0
				gwCli.resp.GoodputGenerationTokensPerSecondCILow = 108.0
				sloMetRec := fx.rec
				if tc.restartBeforeSLOMet {
					sloMetRec = fx.newRec()
				}
				*fx.now = fx.now.Add(120 * time.Second)
				_, err = sloMetRec.Reconcile(context.Background(), fx.req)
				require.NoError(t, err)

				require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
				rs := findForgerRoleStatus(&live, "decode")
				require.NotNil(t, rs)
				assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
				assert.Nil(t, rs.ActiveSandbox)
				require.Len(t, rs.Generations, 1)
				assert.Equal(t, workercore.ModelDeploymentForgerGenerationOutcomeSkipped, rs.Generations[0].Outcome)
				assert.Equal(t, workercore.ModelDeploymentForgerReasonSLOMet, rs.Generations[0].Reason)
				gotFP, gotKeys, hasClause := parseForgerMoEFusedBlockFallbackClause(rs.Generations[0].Message)
				require.True(t, hasClause, "interposed SLOMet must carry forward prior stalled moe_fused_block fallback clause: %q", rs.Generations[0].Message)
				assert.Equal(t, fp, gotFP)
				assert.Equal(t, []string{moeKey}, gotKeys)
				assert.Equal(t, []string{moeKey}, sloMetRec.loadStalledMoEFusedBlockKeys(live.UID, "decode", fp))

				// Serving drops below SLO again; next deficit launch stays on constituents instead of bouncing back.
				gwCli.resp.GoodputGenerationTokensPerSecond = 80.0
				gwCli.resp.GoodputGenerationTokensPerSecondCILow = 75.0
				activeRec := sloMetRec
				if tc.restartAfterSLOMet {
					activeRec = fx.newRec()
				}
				*fx.now = fx.now.Add(120 * time.Second)
				_, err = activeRec.Reconcile(context.Background(), fx.req)
				require.NoError(t, err)
				*fx.now = fx.now.Add(120 * time.Second)
				_, err = activeRec.Reconcile(context.Background(), fx.req)
				require.NoError(t, err)

				require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
				rs = findForgerRoleStatus(&live, "decode")
				require.NotNil(t, rs)
				require.NotNil(t, rs.ActiveSandbox)
				freq3 := fx.readReq(rs.ActiveSandbox.ConfigMapName)
				assert.NotContains(t, freq3.TargetKernelKeys, moeKey, "deficit launch after interposed SLOMet must not bounce back to stalled moe_fused_block")
				assert.Contains(t, freq3.TargetKernelKeys, moeGemmKey)
				assert.Contains(t, freq3.TargetKernelKeys, moePermKey)

				// Promotion clears stalled state so a subsequent SLOMet does NOT carry a fallback clause.
				rs.ActiveSandbox = nil
				finMeta := meta.NewTime(*fx.now)
				activeRec.commitGenerationOutcome(&live, rs, workercore.ModelDeploymentForgerGenerationStatus{
					Generation: rs.ActiveGeneration,
					Outcome:    workercore.ModelDeploymentForgerGenerationOutcomePromoted,
					Reason:     "ShadowPublished",
					Message:    "promoted constituent kernel artifact",
					FinishedAt: &finMeta,
				})
				rs.Phase = workercore.ModelDeploymentForgerRolePhaseIdle
				require.NoError(t, fx.cli.Status().Update(context.Background(), &live))
				assert.Empty(t, activeRec.loadStalledMoEFusedBlockKeys(live.UID, "decode", fp))

				gwCli.resp.GoodputGenerationTokensPerSecond = 115.0
				gwCli.resp.GoodputGenerationTokensPerSecondCILow = 108.0
				*fx.now = fx.now.Add(120 * time.Second)
				_, err = activeRec.Reconcile(context.Background(), fx.req)
				require.NoError(t, err)

				require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
				rs = findForgerRoleStatus(&live, "decode")
				require.NotNil(t, rs)
				require.Len(t, rs.Generations, 1)
				assert.Equal(t, workercore.ModelDeploymentForgerReasonSLOMet, rs.Generations[0].Reason)
				_, _, hasClauseAfterPromo := parseForgerMoEFusedBlockFallbackClause(rs.Generations[0].Message)
				assert.False(t, hasClauseAfterPromo, "SLOMet after promotion must not emit a fallback clause")

				// Runner fingerprint change also evicts a persisted fallback clause on SLOMet instead of carrying over oldFP.
				persistedAt := meta.NewTime(*fx.now)
				rs.Generations = []workercore.ModelDeploymentForgerGenerationStatus{{
					Generation: rs.ActiveGeneration,
					Outcome:    workercore.ModelDeploymentForgerGenerationOutcomeSkipped,
					Reason:     workercore.ModelDeploymentForgerReasonSLOMet,
					Message:    forgerMoEFusedBlockFallbackClause(fp, []string{moeKey}) + " serving Goodput window already satisfies configured explicit SLO targets",
					FinishedAt: &persistedAt,
				}}
				require.NoError(t, fx.cli.Status().Update(context.Background(), &live))
				activeRec.rememberStalledMoEFusedBlockKeys(live.UID, "decode", fp, []string{moeKey})

				live.Spec.Sandbox.Runner.Image = "registry.local/forge-runner:v2"
				require.NoError(t, fx.cli.Update(context.Background(), &live))
				*fx.now = fx.now.Add(120 * time.Second)
				_, err = activeRec.Reconcile(context.Background(), fx.req)
				require.NoError(t, err)

				require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
				rs = findForgerRoleStatus(&live, "decode")
				require.NotNil(t, rs)
				require.Len(t, rs.Generations, 1)
				assert.Equal(t, workercore.ModelDeploymentForgerReasonSLOMet, rs.Generations[0].Reason)
				_, _, hasClauseAfterFPChange := parseForgerMoEFusedBlockFallbackClause(rs.Generations[0].Message)
				assert.False(t, hasClauseAfterFPChange, "SLOMet after runner fingerprint change must evict persisted old-fingerprint fallback clause")
				assert.Empty(t, activeRec.loadStalledMoEFusedBlockKeys(live.UID, "decode", fp))
			})
		}
	})

	t.Run("interposed SLOGapUnreachableByKernel preserves stalled moe_fused_block keys across restart", func(t *testing.T) {
		fx := newFixture(t, allBottlenecks())
		gwCli := &staticGoodputClient{
			resp: &runtimecontrol.GoodputWindowResponse{
				BootID:                                "b1",
				WindowSeconds:                         60,
				TotalCompleted:                        40,
				NGood:                                 40,
				GoodputRequestsPerSecond:              0.8,
				GoodputGenerationTokensPerSecond:      80.0,
				GoodputGenerationTokensPerSecondCILow: 75.0,
				TTFTMilliseconds:                      200.0,
				TTFTMillisecondsCIHigh:                220.0,
				ITLMilliseconds:                       20.0,
				ITLMillisecondsCIHigh:                 24.0,
				ErrorRate:                             0.0,
				ErrorCIHigh:                           0.01,
			},
		}
		fx.rec.GoodputClient = gwCli
		origNewRec := fx.newRec
		fx.newRec = func() *ModelDeploymentForgerReconciler {
			rec := origNewRec()
			rec.GoodputClient = gwCli
			return rec
		}

		var live workercore.ModelDeploymentForger
		require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
		live.Spec.Roles[0].SLO = &workercore.ModelDeploymentForgerRoleSLOSpec{
			Scope:                           workercore.ModelDeploymentForgerSLOScopeRole,
			Metric:                          workercore.ModelDeploymentForgerSLOMetricGoodput,
			WindowSeconds:                   60,
			TargetGenerationTokensPerSecond: ptr.To(resource.MustParse("100")),
		}
		require.NoError(t, fx.cli.Update(context.Background(), &live))

		*fx.now = fx.now.Add(120 * time.Second)
		_, err := fx.rec.Reconcile(context.Background(), fx.req)
		require.NoError(t, err)
		*fx.now = fx.now.Add(120 * time.Second)
		live = runGen1RunnerNoKernel(t, fx)
		fp := fx.rec.forgerRunnerFingerprintWithKnowledgePacks(context.Background(), &live)

		// Transiently low non-overlapped kernel share triggers SLOGapUnreachableByKernel skip.
		fx.probe.startResp.Payload.WindowMetrics = &runtimecontrol.ProbeWindowMetrics{
			WindowElapsedUs:            60_000_000,
			StepCount:                  120,
			IsSaturated:                true,
			NonOverlappedShareInterval: []float64{0.05, 0.05},
			StageBaselines: []runtimecontrol.ProbeStageBaseline{{
				StageID:    "step",
				MeanStepUs: 10000.0,
				StepCount:  120,
			}},
		}
		*fx.now = fx.now.Add(120 * time.Second)
		_, err = fx.rec.Reconcile(context.Background(), fx.req)
		require.NoError(t, err)

		require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
		rs := findForgerRoleStatus(&live, "decode")
		require.NotNil(t, rs)
		assert.Nil(t, rs.ActiveSandbox)
		require.Len(t, rs.Generations, 1)
		assert.Equal(t, workercore.ModelDeploymentForgerGenerationOutcomeSkipped, rs.Generations[0].Outcome)
		assert.Equal(t, workercore.ModelDeploymentForgerReasonSLOGapUnreachableByKernel, rs.Generations[0].Reason)
		gotFP, gotKeys, hasClause := parseForgerMoEFusedBlockFallbackClause(rs.Generations[0].Message)
		require.True(t, hasClause, "SLOGapUnreachableByKernel must carry forward prior stalled moe_fused_block clause: %q", rs.Generations[0].Message)
		assert.Equal(t, fp, gotFP)
		assert.Equal(t, []string{moeKey}, gotKeys)
		assert.Equal(t, []string{moeKey}, fx.rec.loadStalledMoEFusedBlockKeys(live.UID, "decode", fp))

		// Once kernel share is reachable again after controller restart, Gen 3 stays on constituents.
		fx.probe.startResp.Payload.WindowMetrics = nil
		restartedRec := fx.newRec()
		*fx.now = fx.now.Add(120 * time.Second)
		_, err = restartedRec.Reconcile(context.Background(), fx.req)
		require.NoError(t, err)

		require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
		rs = findForgerRoleStatus(&live, "decode")
		require.NotNil(t, rs)
		require.NotNil(t, rs.ActiveSandbox)
		freq3 := fx.readReq(rs.ActiveSandbox.ConfigMapName)
		assert.NotContains(t, freq3.TargetKernelKeys, moeKey, "launch after interposed SLOGapUnreachableByKernel must not bounce back to stalled moe_fused_block")
		assert.Contains(t, freq3.TargetKernelKeys, moeGemmKey)
		assert.Contains(t, freq3.TargetKernelKeys, moePermKey)
	})

	t.Run("multiple moe_fused_block keys with maxKernels=1 merge stalled keys across generations and restart", func(t *testing.T) {
		moeKey1 := "vllm/0.19/nvidia/sm_90a/moe_fused_block/289038ca00000001"
		moeKey2 := "vllm/0.19/nvidia/sm_90a/moe_fused_block/289038ca00000002"
		fx := newFixture(t, []runtimecontrol.ProbeBottleneck{
			{LocalKernelKey: moeKey1, OpFamily: modelkernelkey.OpFamilyMoEFusedBlock, GPUTimeUs: 5000.0, GPUTimeSharePercent: 50.0, CallCount: 32},
			{LocalKernelKey: moeKey2, OpFamily: modelkernelkey.OpFamilyMoEFusedBlock, GPUTimeUs: 3000.0, GPUTimeSharePercent: 30.0, CallCount: 32},
			{LocalKernelKey: moeGemmKey, OpFamily: modelkernelkey.OpFamilyMoEGroupedGEMM, GPUTimeUs: 2000.0, GPUTimeSharePercent: 20.0, CallCount: 32},
		})
		var live workercore.ModelDeploymentForger
		require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
		live.Spec.Roles[0].MaxKernelsPerGeneration = 1
		require.NoError(t, fx.cli.Update(context.Background(), &live))

		// Gen 1 targets moeKey1 and stalls.
		_, err := fx.rec.Reconcile(context.Background(), fx.req)
		require.NoError(t, err)
		require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
		rs := findForgerRoleStatus(&live, "decode")
		require.NotNil(t, rs)
		require.NotNil(t, rs.ActiveSandbox)
		assert.Equal(t, []string{moeKey1}, fx.readReq(rs.ActiveSandbox.ConfigMapName).TargetKernelKeys)

		fx.failGen(rs.ActiveSandbox.PodName)
		_, err = fx.rec.Reconcile(context.Background(), fx.req)
		require.NoError(t, err)

		// Gen 2 skips stalled moeKey1, targets moeKey2 (still suppressing moeGemmKey), and stalls.
		*fx.now = fx.now.Add(120 * time.Second)
		_, err = fx.rec.Reconcile(context.Background(), fx.req)
		require.NoError(t, err)
		require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
		rs = findForgerRoleStatus(&live, "decode")
		require.NotNil(t, rs)
		require.NotNil(t, rs.ActiveSandbox)
		assert.Equal(t, int64(2), rs.ActiveGeneration)
		assert.Equal(t, []string{moeKey2}, fx.readReq(rs.ActiveSandbox.ConfigMapName).TargetKernelKeys)

		fx.failGen(rs.ActiveSandbox.PodName)
		_, err = fx.rec.Reconcile(context.Background(), fx.req)
		require.NoError(t, err)

		require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
		rs = findForgerRoleStatus(&live, "decode")
		require.NotNil(t, rs)
		require.Len(t, rs.Generations, 1)
		fp := fx.rec.forgerRunnerFingerprintWithKnowledgePacks(context.Background(), &live)
		gotFP, gotKeys, ok := parseForgerMoEFusedBlockFallbackClause(rs.Generations[0].Message)
		require.True(t, ok)
		assert.Equal(t, fp, gotFP)
		assert.Equal(t, []string{moeKey1, moeKey2}, gotKeys, "persisted clause must merge stalled moe_fused_block keys")
		assert.Equal(t, 1, strings.Count(rs.Generations[0].Message, forgerMoEFusedBlockFallbackClausePrefix),
			"replaceGenerationClauseByPrefix must emit at most one fallback clause")

		// Simulate operator restart before Gen 3: both stalled moe_fused_block keys stay excluded and moeGemmKey unlocks.
		restartedRec := fx.newRec()
		*fx.now = fx.now.Add(120 * time.Second)
		_, err = restartedRec.Reconcile(context.Background(), fx.req)
		require.NoError(t, err)
		require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
		rs = findForgerRoleStatus(&live, "decode")
		require.NotNil(t, rs)
		require.NotNil(t, rs.ActiveSandbox)
		assert.Equal(t, int64(3), rs.ActiveGeneration)
		assert.Equal(t, []string{moeGemmKey}, fx.readReq(rs.ActiveSandbox.ConfigMapName).TargetKernelKeys)
	})

	t.Run("non-RunnerNoKernel exits do not stall moe_fused_block", func(t *testing.T) {
		cases := []struct {
			name         string
			mutatePod    func(t *testing.T, fx *fixture, pod *core.Pod, mdf *workercore.ModelDeploymentForger)
			wantOutcome  workercore.ModelDeploymentForgerGenerationOutcome
			wantReason   string
			checkNextGen bool
		}{
			{
				name: "BudgetExhausted",
				mutatePod: func(t *testing.T, _ *fixture, pod *core.Pod, _ *workercore.ModelDeploymentForger) {
					pod.Status.Phase = core.PodFailed
					pod.Status.InitContainerStatuses = []core.ContainerStatus{{
						Name: modelforger.RunnerContainerName,
						State: core.ContainerState{Terminated: &core.ContainerStateTerminated{
							ExitCode: 1,
							Message:  modelforger.RunnerBudgetExhaustedPrefix + ": lifetime cap reached",
						}},
					}}
				},
				wantOutcome: workercore.ModelDeploymentForgerGenerationOutcomeSkipped,
				wantReason:  workercore.ModelDeploymentForgerReasonBudgetExhausted,
			},
			{
				name: "RunnerFailed exit 2",
				mutatePod: func(t *testing.T, _ *fixture, pod *core.Pod, _ *workercore.ModelDeploymentForger) {
					pod.Status.Phase = core.PodFailed
					pod.Status.InitContainerStatuses = []core.ContainerStatus{{
						Name: modelforger.RunnerContainerName,
						State: core.ContainerState{Terminated: &core.ContainerStateTerminated{
							ExitCode: 2,
							Message:  "ValueError: missing FORGE_MODEL",
						}},
					}}
				},
				wantOutcome: workercore.ModelDeploymentForgerGenerationOutcomeFailed,
				wantReason:  "RunnerFailed",
			},
			{
				name: "VerificationFailed",
				mutatePod: func(t *testing.T, _ *fixture, pod *core.Pod, _ *workercore.ModelDeploymentForger) {
					pod.Status.Phase = core.PodFailed
					pod.Status.InitContainerStatuses = []core.ContainerStatus{
						{
							Name:  modelforger.RunnerContainerName,
							State: core.ContainerState{Terminated: &core.ContainerStateTerminated{ExitCode: 0}},
						},
						{
							Name: modelforger.VerifierContainerName,
							State: core.ContainerState{Terminated: &core.ContainerStateTerminated{
								ExitCode: 1,
								Message:  "VerificationError: max_abs_err exceeded",
							}},
						},
					}
				},
				wantOutcome:  workercore.ModelDeploymentForgerGenerationOutcomeFailed,
				wantReason:   "VerificationFailed",
				checkNextGen: true,
			},
			{
				name: "SandboxTimeout",
				mutatePod: func(t *testing.T, fx *fixture, pod *core.Pod, mdf *workercore.ModelDeploymentForger) {
					pod.Status.Phase = core.PodRunning
					pod.Status.InitContainerStatuses = []core.ContainerStatus{{
						Name:  modelforger.RunnerContainerName,
						State: core.ContainerState{Running: &core.ContainerStateRunning{}},
					}}
					*fx.now = fx.now.Add(time.Duration(effectiveSandboxTimeoutSeconds(mdf)+60) * time.Second)
				},
				wantOutcome:  workercore.ModelDeploymentForgerGenerationOutcomeFailed,
				wantReason:   "SandboxTimeout",
				checkNextGen: true,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				fx := newFixture(t, allBottlenecks())
				_, err := fx.rec.Reconcile(context.Background(), fx.req)
				require.NoError(t, err)

				var live workercore.ModelDeploymentForger
				require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
				rs := findForgerRoleStatus(&live, "decode")
				require.NotNil(t, rs)
				require.NotNil(t, rs.ActiveSandbox)

				sbKey := types.NamespacedName{Namespace: fx.md.Namespace, Name: rs.ActiveSandbox.PodName}
				var sbPod core.Pod
				require.NoError(t, fx.cli.Get(context.Background(), sbKey, &sbPod))
				sbPod.Spec.NodeName = "node-0"
				require.NoError(t, fx.cli.Update(context.Background(), &sbPod))
				require.NoError(t, fx.cli.Get(context.Background(), sbKey, &sbPod))
				tc.mutatePod(t, fx, &sbPod, &live)
				require.NoError(t, fx.cli.Status().Update(context.Background(), &sbPod))

				_, err = fx.rec.Reconcile(context.Background(), fx.req)
				require.NoError(t, err)

				require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
				rs = findForgerRoleStatus(&live, "decode")
				require.NotNil(t, rs)
				require.Len(t, rs.Generations, 1)
				assert.Equal(t, tc.wantOutcome, rs.Generations[0].Outcome)
				assert.Equal(t, tc.wantReason, rs.Generations[0].Reason)
				_, _, hasClause := parseForgerMoEFusedBlockFallbackClause(rs.Generations[0].Message)
				assert.False(t, hasClause)
				fp := fx.rec.forgerRunnerFingerprintWithKnowledgePacks(context.Background(), &live)
				assert.Empty(t, fx.rec.resolveStalledMoEFusedBlockKeys(live.UID, "decode", fp, rs))

				if tc.checkNextGen {
					*fx.now = fx.now.Add(120 * time.Second)
					_, err = fx.rec.Reconcile(context.Background(), fx.req)
					require.NoError(t, err)
					require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
					rs = findForgerRoleStatus(&live, "decode")
					require.NotNil(t, rs)
					require.NotNil(t, rs.ActiveSandbox)
					freq2 := fx.readReq(rs.ActiveSandbox.ConfigMapName)
					assert.Contains(t, freq2.TargetKernelKeys, moeKey)
					assert.NotContains(t, freq2.TargetKernelKeys, moeGemmKey)
					assert.NotContains(t, freq2.TargetKernelKeys, moePermKey)
				}
			})
		}
	})

	t.Run("ConfigMap read failure modes distinguish NotFound or empty from transient API errors", func(t *testing.T) {
		t.Run("NotFound ConfigMap cleans up normally", func(t *testing.T) {
			fx := newFixture(t, allBottlenecks())
			_, err := fx.rec.Reconcile(context.Background(), fx.req)
			require.NoError(t, err)

			var live workercore.ModelDeploymentForger
			require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
			rs := findForgerRoleStatus(&live, "decode")
			require.NotNil(t, rs)
			require.NotNil(t, rs.ActiveSandbox)
			podName := rs.ActiveSandbox.PodName
			cmName := rs.ActiveSandbox.ConfigMapName

			require.NoError(t, fx.cli.Delete(context.Background(), &core.ConfigMap{
				ObjectMeta: meta.ObjectMeta{Namespace: fx.md.Namespace, Name: cmName},
			}))
			fx.failGen(podName)

			_, err = fx.rec.Reconcile(context.Background(), fx.req)
			require.NoError(t, err)
			require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
			rs = findForgerRoleStatus(&live, "decode")
			require.NotNil(t, rs)
			assert.Nil(t, rs.ActiveSandbox)
			assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
			assert.True(t, kerrors.IsNotFound(fx.cli.Get(context.Background(), ctrlcli.ObjectKey{Namespace: fx.md.Namespace, Name: podName}, &core.Pod{})))
			require.Len(t, rs.Generations, 1)
			assert.Equal(t, forgerReasonRunnerNoKernel, rs.Generations[0].Reason)
		})

		t.Run("empty ConfigMapName cleans up normally", func(t *testing.T) {
			fx := newFixture(t, allBottlenecks())
			_, err := fx.rec.Reconcile(context.Background(), fx.req)
			require.NoError(t, err)

			var live workercore.ModelDeploymentForger
			require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
			rs := findForgerRoleStatus(&live, "decode")
			require.NotNil(t, rs)
			require.NotNil(t, rs.ActiveSandbox)
			podName := rs.ActiveSandbox.PodName
			rs.ActiveSandbox.ConfigMapName = ""
			require.NoError(t, fx.cli.Status().Update(context.Background(), &live))
			fx.failGen(podName)

			_, err = fx.rec.Reconcile(context.Background(), fx.req)
			require.NoError(t, err)
			require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
			rs = findForgerRoleStatus(&live, "decode")
			require.NotNil(t, rs)
			assert.Nil(t, rs.ActiveSandbox)
			assert.True(t, kerrors.IsNotFound(fx.cli.Get(context.Background(), ctrlcli.ObjectKey{Namespace: fx.md.Namespace, Name: podName}, &core.Pod{})))
		})

		t.Run("transient ConfigMap API error requeues without deleting ConfigMap or Pod", func(t *testing.T) {
			fx := newFixture(t, allBottlenecks())
			_, err := fx.rec.Reconcile(context.Background(), fx.req)
			require.NoError(t, err)

			var live workercore.ModelDeploymentForger
			require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
			rs := findForgerRoleStatus(&live, "decode")
			require.NotNil(t, rs)
			require.NotNil(t, rs.ActiveSandbox)
			podName := rs.ActiveSandbox.PodName
			cmName := rs.ActiveSandbox.ConfigMapName
			fx.failGen(podName)

			transientErr := errors.New("apiserver temporary unavailable")
			var failCMGet atomic.Bool
			failCMGet.Store(true)
			errCli := interceptor.NewClient(fx.cli.(ctrlcli.WithWatch), interceptor.Funcs{
				Get: func(ctx context.Context, c ctrlcli.WithWatch, key ctrlcli.ObjectKey, obj ctrlcli.Object, opts ...ctrlcli.GetOption) error {
					if _, isCM := obj.(*core.ConfigMap); isCM && key.Name == cmName && failCMGet.Load() {
						return transientErr
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
			fx.rec.Client = errCli
			fx.rec.APIReader = errCli

			_, err = fx.rec.Reconcile(context.Background(), fx.req)
			require.ErrorIs(t, err, transientErr)
			require.NoError(t, fx.cli.Get(context.Background(), ctrlcli.ObjectKey{Namespace: fx.md.Namespace, Name: cmName}, &core.ConfigMap{}),
				"transient API error must not delete sandbox ConfigMap")
			require.NoError(t, fx.cli.Get(context.Background(), ctrlcli.ObjectKey{Namespace: fx.md.Namespace, Name: podName}, &core.Pod{}),
				"transient API error must not delete sandbox Pod")
			require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
			rs = findForgerRoleStatus(&live, "decode")
			require.NotNil(t, rs)
			assert.NotNil(t, rs.ActiveSandbox, "transient API error must preserve ActiveSandbox for retry")

			// Once transient API error clears, retry records fallback clause and cleans up.
			failCMGet.Store(false)
			_, err = fx.rec.Reconcile(context.Background(), fx.req)
			require.NoError(t, err)
			require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
			rs = findForgerRoleStatus(&live, "decode")
			require.NotNil(t, rs)
			assert.Nil(t, rs.ActiveSandbox)
			require.Len(t, rs.Generations, 1)
			_, gotKeys, ok := parseForgerMoEFusedBlockFallbackClause(rs.Generations[0].Message)
			require.True(t, ok)
			assert.Equal(t, []string{moeKey}, gotKeys)
		})

		t.Run("transient knowledge-pack ModelArtifact error in probe does not evict stalled state", func(t *testing.T) {
			fx := newFixture(t, allBottlenecks())
			kpArtifact := &workercore.ModelArtifact{
				ObjectMeta: meta.ObjectMeta{
					Namespace: fx.md.Namespace,
					Name:      "kp-pack-1",
					UID:       "ma-uid-kp-1",
				},
				Spec: workercore.ModelArtifactSpec{
					Source: workercore.ModelArtifactSource{
						HuggingFace: &workercore.ModelArtifactHubSource{
							Repository: "org/moe-kernel-kb",
							Revision:   strings.Repeat("a", 40),
						},
					},
				},
			}
			require.NoError(t, fx.cli.Create(context.Background(), kpArtifact))
			kpArtifact.Status = workercore.ModelArtifactStatus{
				Resolved: &workercore.ModelArtifactResolved{
					ManifestDigest: "sha256:" + strings.Repeat("e", 64),
					ResolvedTime:   meta.NewTime(*fx.now),
				},
				Nodes: &workercore.ModelArtifactNodes{Ready: 1},
			}
			ModelArtifactConditionResolved.True(kpArtifact, "Resolved", "resolved")
			require.NoError(t, fx.cli.Status().Update(context.Background(), kpArtifact))

			var live workercore.ModelDeploymentForger
			require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
			live.Spec.Sandbox.KnowledgePacks = []workercore.ModelDeploymentForgerKnowledgePack{{
				Name: "pack-1",
				Source: workercore.ModelDeploymentForgerKnowledgePackSource{
					ArtifactRef: &workercore.ModelDeploymentForgerKnowledgePackArtifactRef{Name: kpArtifact.Name},
				},
			}}
			require.NoError(t, fx.cli.Update(context.Background(), &live))

			live = runGen1RunnerNoKernel(t, fx)
			goodFP, fpErr := fx.rec.tryForgerRunnerFingerprintWithKnowledgePacks(context.Background(), &live)
			require.NoError(t, fpErr)
			require.Equal(t, []string{moeKey}, fx.rec.loadStalledMoEFusedBlockKeys(live.UID, "decode", goodFP))

			transientErr := errors.New("modelartifact apiserver timeout")
			var failMAGet atomic.Bool
			failMAGet.Store(true)
			errCli := interceptor.NewClient(fx.cli.(ctrlcli.WithWatch), interceptor.Funcs{
				Get: func(ctx context.Context, c ctrlcli.WithWatch, key ctrlcli.ObjectKey, obj ctrlcli.Object, opts ...ctrlcli.GetOption) error {
					if _, isMA := obj.(*workercore.ModelArtifact); isMA && key.Name == kpArtifact.Name && failMAGet.Load() {
						return transientErr
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
			fx.rec.Client = errCli
			fx.rec.APIReader = errCli

			*fx.now = fx.now.Add(120 * time.Second)
			_, err := fx.rec.Reconcile(context.Background(), fx.req)
			require.ErrorIs(t, err, transientErr)
			assert.Equal(t, []string{moeKey}, fx.rec.loadStalledMoEFusedBlockKeys(live.UID, "decode", goodFP),
				"transient ModelArtifact error must not evict valid stalled moe_fused_block state")
		})
	})

	t.Run("constituents present in probe but already covered or quarantined keep moe_fused_block eligible", func(t *testing.T) {
		cases := []struct {
			name        string
			quarantined bool
		}{
			{name: "constituents covered by active artifact", quarantined: false},
			{name: "constituents quarantined for role and runner", quarantined: true},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				fx := newFixture(t, []runtimecontrol.ProbeBottleneck{
					{LocalKernelKey: moeKey, OpFamily: modelkernelkey.OpFamilyMoEFusedBlock, GPUTimeUs: 4800.0, GPUTimeSharePercent: 48.0, CallCount: 32},
					{LocalKernelKey: moeGemmKey, OpFamily: modelkernelkey.OpFamilyMoEGroupedGEMM, GPUTimeUs: 3000.0, GPUTimeSharePercent: 30.0, CallCount: 32},
					{LocalKernelKey: moePermKey, OpFamily: modelkernelkey.OpFamilyMoEPermuteUnpermute, GPUTimeUs: 1800.0, GPUTimeSharePercent: 18.0, CallCount: 32},
				})
				live := runGen1RunnerNoKernel(t, fx)
				fp := fx.rec.forgerRunnerFingerprintWithKnowledgePacks(context.Background(), &live)

				mkaName := "qwen-decode-forger-decode-gen-99"
				mka := &workercore.ModelKernelArtifact{
					ObjectMeta: meta.ObjectMeta{
						Namespace: fx.md.Namespace,
						Name:      mkaName,
						Labels: map[string]string{
							modelforger.SandboxLabelRole: "decode",
						},
						Annotations: map[string]string{
							forgerRunnerFingerprintAnnotationKey: fp,
						},
					},
					Spec: workercore.ModelKernelArtifactSpec{
						Source: workercore.ModelKernelArtifactSource{
							NodeStore: &workercore.ModelKernelArtifactNodeStoreSource{
								ManifestDigest: "sha256:" + strings.Repeat("c", 64),
								SeedNode:       "node-0",
								ForgerRef: workercore.ModelKernelArtifactForgerReference{
									Name: live.Name,
									UID:  string(live.UID),
								},
							},
						},
						Compatibility: workercore.ModelKernelArtifactCompatibility{
							Engine:        "vLLM",
							EngineVersion: "0.19",
							Manufacturer:  nodefeature.ManufacturerNVIDIA,
							Architecture:  "sm_90a",
							KernelKeys:    []string{moeGemmKey, moePermKey},
						},
					},
					Status: workercore.ModelKernelArtifactStatus{
						Quarantined: tc.quarantined,
					},
				}
				if !tc.quarantined {
					ModelKernelArtifactConditionResolved.True(mka, workercore.ModelKernelArtifactReasonResolved, "resolved")
				}
				require.NoError(t, fx.cli.Create(context.Background(), mka))
				if !tc.quarantined {
					require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
					rs := findForgerRoleStatus(&live, "decode")
					require.NotNil(t, rs)
					rs.ActiveKernelArtifact = mkaName
					require.NoError(t, fx.cli.Status().Update(context.Background(), &live))
				}

				*fx.now = fx.now.Add(120 * time.Second)
				_, err := fx.rec.Reconcile(context.Background(), fx.req)
				require.NoError(t, err)

				require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
				rs := findForgerRoleStatus(&live, "decode")
				require.NotNil(t, rs)
				assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseForging, rs.Phase)
				require.NotNil(t, rs.ActiveSandbox)
				freq2 := fx.readReq(rs.ActiveSandbox.ConfigMapName)
				assert.Equal(t, []string{moeKey}, freq2.TargetKernelKeys,
					"when all probe constituents are covered or quarantined, stalled moe_fused_block must not be dropped")
			})
		}
	})

	t.Run("cleanupRemovedRoles and forgetForgerState clear stalled moe_fused_block state", func(t *testing.T) {
		fx := newFixture(t, allBottlenecks())
		fp := fx.rec.forgerRunnerFingerprintWithKnowledgePacks(context.Background(), fx.mdf)
		fx.rec.rememberStalledMoEFusedBlockKeys(fx.mdf.UID, "decode", fp, []string{moeKey})
		fx.rec.rememberStalledMoEFusedBlockKeys(fx.mdf.UID, "prefill", fp, []string{moeKey})

		mdfWithRemovedRole := fx.mdf.DeepCopy()
		mdfWithRemovedRole.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{
			{Name: "decode", Phase: workercore.ModelDeploymentForgerRolePhaseIdle},
			{Name: "prefill", Phase: workercore.ModelDeploymentForgerRolePhaseIdle},
		}
		require.NoError(t, fx.rec.cleanupRemovedRoles(context.Background(), mdfWithRemovedRole, fx.md, *fx.now))
		assert.Empty(t, fx.rec.loadStalledMoEFusedBlockKeys(fx.mdf.UID, "prefill", fp),
			"cleanupRemovedRoles must clear stalled state for removed role")
		assert.Equal(t, []string{moeKey}, fx.rec.loadStalledMoEFusedBlockKeys(fx.mdf.UID, "decode", fp),
			"cleanupRemovedRoles must preserve stalled state for retained role")

		fx.rec.forgetForgerState(fx.mdf.UID)
		assert.Empty(t, fx.rec.loadStalledMoEFusedBlockKeys(fx.mdf.UID, "decode", fp),
			"forgetForgerState must clear all stalled moe_fused_block entries for the forger")
	})

	t.Run("interposed BudgetExhausted preserves previously stalled moe_fused_block keys without stalling current key", func(t *testing.T) {
		moeKey1 := "vllm/0.19/nvidia/sm_90a/moe_fused_block/289038ca00000011"
		moeKey2 := "vllm/0.19/nvidia/sm_90a/moe_fused_block/289038ca00000022"
		for _, restartAfterBudget := range []bool{false, true} {
			name := "in-memory"
			if restartAfterBudget {
				name = "after-restart"
			}
			t.Run(name, func(t *testing.T) {
				fx := newFixture(t, []runtimecontrol.ProbeBottleneck{
					{LocalKernelKey: moeKey1, OpFamily: modelkernelkey.OpFamilyMoEFusedBlock, GPUTimeUs: 5000.0, GPUTimeSharePercent: 50.0, CallCount: 32},
					{LocalKernelKey: moeKey2, OpFamily: modelkernelkey.OpFamilyMoEFusedBlock, GPUTimeUs: 3000.0, GPUTimeSharePercent: 30.0, CallCount: 32},
					{LocalKernelKey: moeGemmKey, OpFamily: modelkernelkey.OpFamilyMoEGroupedGEMM, GPUTimeUs: 2000.0, GPUTimeSharePercent: 20.0, CallCount: 32},
				})
				var live workercore.ModelDeploymentForger
				require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
				live.Spec.Roles[0].MaxKernelsPerGeneration = 1
				require.NoError(t, fx.cli.Update(context.Background(), &live))

				// Gen 1 targets moeKey1 and exits RunnerNoKernel -> moeKey1 becomes stalled.
				_, err := fx.rec.Reconcile(context.Background(), fx.req)
				require.NoError(t, err)
				require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
				rs := findForgerRoleStatus(&live, "decode")
				require.NotNil(t, rs)
				require.NotNil(t, rs.ActiveSandbox)
				assert.Equal(t, []string{moeKey1}, fx.readReq(rs.ActiveSandbox.ConfigMapName).TargetKernelKeys)

				fx.failGen(rs.ActiveSandbox.PodName)
				_, err = fx.rec.Reconcile(context.Background(), fx.req)
				require.NoError(t, err)

				// Gen 2 skips stalled moeKey1 and targets moeKey2, then exits with BUDGET_EXHAUSTED.
				*fx.now = fx.now.Add(120 * time.Second)
				_, err = fx.rec.Reconcile(context.Background(), fx.req)
				require.NoError(t, err)
				require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
				rs = findForgerRoleStatus(&live, "decode")
				require.NotNil(t, rs)
				require.NotNil(t, rs.ActiveSandbox)
				assert.Equal(t, int64(2), rs.ActiveGeneration)
				assert.Equal(t, []string{moeKey2}, fx.readReq(rs.ActiveSandbox.ConfigMapName).TargetKernelKeys)

				sbKey := types.NamespacedName{Namespace: fx.md.Namespace, Name: rs.ActiveSandbox.PodName}
				var sbPod core.Pod
				require.NoError(t, fx.cli.Get(context.Background(), sbKey, &sbPod))
				sbPod.Spec.NodeName = "node-0"
				require.NoError(t, fx.cli.Update(context.Background(), &sbPod))
				require.NoError(t, fx.cli.Get(context.Background(), sbKey, &sbPod))
				sbPod.Status.Phase = core.PodFailed
				sbPod.Status.InitContainerStatuses = []core.ContainerStatus{{
					Name: modelforger.RunnerContainerName,
					State: core.ContainerState{Terminated: &core.ContainerStateTerminated{
						ExitCode: 1,
						Message:  modelforger.RunnerBudgetExhaustedPrefix + ": lifetime cap reached",
					}},
				}}
				require.NoError(t, fx.cli.Status().Update(context.Background(), &sbPod))

				_, err = fx.rec.Reconcile(context.Background(), fx.req)
				require.NoError(t, err)

				require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
				rs = findForgerRoleStatus(&live, "decode")
				require.NotNil(t, rs)
				require.Len(t, rs.Generations, 1)
				assert.Equal(t, workercore.ModelDeploymentForgerGenerationOutcomeSkipped, rs.Generations[0].Outcome)
				assert.Equal(t, workercore.ModelDeploymentForgerReasonBudgetExhausted, rs.Generations[0].Reason)
				fp := fx.rec.forgerRunnerFingerprintWithKnowledgePacks(context.Background(), &live)
				gotFP, gotKeys, ok := parseForgerMoEFusedBlockFallbackClause(rs.Generations[0].Message)
				require.True(t, ok, "BudgetExhausted must carry forward prior stalled fallback clause")
				assert.Equal(t, fp, gotFP)
				assert.Equal(t, []string{moeKey1}, gotKeys, "BudgetExhausted must carry forward ONLY prior stalled moeKey1, never budget-interrupted moeKey2")
				assert.Equal(t, []string{moeKey1}, fx.rec.loadStalledMoEFusedBlockKeys(live.UID, "decode", fp))

				// Release the BudgetExhausted hold by bumping spec.sandbox.activeDeadlineSeconds
				// (same runner fingerprint).
				live.Spec.Sandbox.ActiveDeadlineSeconds = 5400
				require.NoError(t, fx.cli.Update(context.Background(), &live))

				activeRec := fx.rec
				if restartAfterBudget {
					activeRec = fx.newRec()
				}
				*fx.now = fx.now.Add(120 * time.Second)
				_, err = activeRec.Reconcile(context.Background(), fx.req)
				require.NoError(t, err)

				require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
				rs = findForgerRoleStatus(&live, "decode")
				require.NotNil(t, rs)
				require.NotNil(t, rs.ActiveSandbox)
				assert.Equal(t, int64(3), rs.ActiveGeneration)
				assert.Equal(t, []string{moeKey2}, fx.readReq(rs.ActiveSandbox.ConfigMapName).TargetKernelKeys,
					"Gen 3 must keep moeKey1 excluded and retry budget-interrupted moeKey2")
			})
		}
	})

	t.Run("corrupted forge-request.json logs error and cleans up without stalling", func(t *testing.T) {
		fx := newFixture(t, allBottlenecks())
		_, err := fx.rec.Reconcile(context.Background(), fx.req)
		require.NoError(t, err)

		var live workercore.ModelDeploymentForger
		require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
		rs := findForgerRoleStatus(&live, "decode")
		require.NotNil(t, rs)
		require.NotNil(t, rs.ActiveSandbox)
		cmKey := ctrlcli.ObjectKey{Namespace: fx.md.Namespace, Name: rs.ActiveSandbox.ConfigMapName}
		var cm core.ConfigMap
		require.NoError(t, fx.cli.Get(context.Background(), cmKey, &cm))
		cm.Data[modelforger.ForgeRequestFileName] = "{not-valid-json"
		require.NoError(t, fx.cli.Update(context.Background(), &cm))

		fx.failGen(rs.ActiveSandbox.PodName)
		_, err = fx.rec.Reconcile(context.Background(), fx.req)
		require.NoError(t, err)

		require.NoError(t, fx.cli.Get(context.Background(), fx.req.NamespacedName, &live))
		rs = findForgerRoleStatus(&live, "decode")
		require.NotNil(t, rs)
		assert.Nil(t, rs.ActiveSandbox)
		require.Len(t, rs.Generations, 1)
		assert.Equal(t, forgerReasonRunnerNoKernel, rs.Generations[0].Reason)
		_, _, hasClause := parseForgerMoEFusedBlockFallbackClause(rs.Generations[0].Message)
		assert.False(t, hasClause)
	})
}
