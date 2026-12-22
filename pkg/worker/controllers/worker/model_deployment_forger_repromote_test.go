package worker

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation/field"
	ctrlrecord "k8s.io/client-go/tools/record"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlinterceptor "sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	kueue "sigs.k8s.io/kueue/apis/kueue/v1beta2"

	gpustack "gpustack.ai/gpustack/api/v1"
	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/modelforger"
	"gpustack.ai/gpustack/pkg/modelkernelkey"
	"gpustack.ai/gpustack/pkg/utils/json"
	"gpustack.ai/gpustack/pkg/worker/runtimecontrol"
)

func TestQuarantineSeverityPinRetentionAndPruning(t *testing.T) {
	t.Run("seedNode pin retained for Soft quarantine only while owning forger is live, dropped for Hard or deleted forger", func(t *testing.T) {
		liveForger := newTestModelDeploymentForger()
		deletingNow := meta.Now()
		deletingForger := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
			f.DeletionTimestamp = &deletingNow
		})

		setOwner := func(k *workercore.ModelKernelArtifact) {
			k.Spec.Source.NodeStore.ForgerRef = workercore.ModelKernelArtifactForgerReference{
				Name: liveForger.Name,
				UID:  string(liveForger.UID),
			}
		}

		softMKA := newNodeStoreKernelArtifact("mdf-decode-gen-1", "team-a", "1", "a", func(k *workercore.ModelKernelArtifact) {
			setOwner(k)
			k.Status.Quarantined = true
			k.Status.QuarantineSeverity = workercore.ModelKernelArtifactQuarantineSeveritySoft
			k.Status.QuarantineReason = workercore.ModelDeploymentForgerReasonCanarySLORegression
		})
		legacySoftMKA := newNodeStoreKernelArtifact("mdf-decode-gen-2", "team-a", "2", "b", func(k *workercore.ModelKernelArtifact) {
			setOwner(k)
			k.Status.Quarantined = true
			k.Status.QuarantineReason = workercore.ModelDeploymentForgerReasonCanarySLORegression
		})
		hardMKA := newNodeStoreKernelArtifact("mdf-decode-gen-3", "team-a", "3", "c", func(k *workercore.ModelKernelArtifact) {
			setOwner(k)
			k.Status.Quarantined = true
			k.Status.QuarantineSeverity = workercore.ModelKernelArtifactQuarantineSeverityHard
			k.Status.QuarantineReason = "KernelLoadError"
		})
		legacyHardMKA := newNodeStoreKernelArtifact("mdf-decode-gen-4", "team-a", "4", "d", func(k *workercore.ModelKernelArtifact) {
			setOwner(k)
			k.Status.Quarantined = true
			k.Status.QuarantineReason = workercore.ModelDeploymentForgerReasonKernelNotDispatched
		})

		stores := []workercore.NodeModelStore{{
			ObjectMeta: meta.ObjectMeta{Name: "node-0"},
			Status: workercore.NodeModelStoreStatus{
				Models: []workercore.NodeModelStoreModel{
					{Digest: softMKA.Spec.Source.NodeStore.ManifestDigest, State: workercore.NodeModelStoreModelStateReady},
					{Digest: legacySoftMKA.Spec.Source.NodeStore.ManifestDigest, State: workercore.NodeModelStoreModelStateReady},
					{Digest: hardMKA.Spec.Source.NodeStore.ManifestDigest, State: workercore.NodeModelStoreModelStateReady},
					{Digest: legacyHardMKA.Spec.Source.NodeStore.ManifestDigest, State: workercore.NodeModelStoreModelStateReady},
				},
			},
		}}

		liveForgers := []workercore.ModelDeploymentForger{*liveForger}
		assert.Equal(t, []string{"node-0"}, kernelArtifactRequiredNodes(softMKA, stores, nil, liveForgers, nil))
		assert.Equal(t, []string{"node-0"}, kernelArtifactRequiredNodes(legacySoftMKA, stores, nil, liveForgers, nil))
		assert.Empty(t, kernelArtifactRequiredNodes(hardMKA, stores, nil, liveForgers, nil))
		assert.Empty(t, kernelArtifactRequiredNodes(legacyHardMKA, stores, nil, liveForgers, nil))

		// Once the owning forger is absent or deleting, Soft seed pins release to prevent pin leaks.
		assert.Empty(t, kernelArtifactRequiredNodes(softMKA, stores, nil, nil, nil))
		assert.Empty(t, kernelArtifactRequiredNodes(softMKA, stores, nil, []workercore.ModelDeploymentForger{*deletingForger}, nil))
	})

	t.Run("pruning keeps Hard tombstones, protects promoteArtifact targets, and prunes aged unreferenced Soft artifacts", func(t *testing.T) {
		mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
			f.Spec.Rollout.MaxRetainedGenerations = 1
			f.Spec.Roles[0].PromoteArtifact = &workercore.ModelDeploymentForgerPromoteArtifactSpec{
				Name:      "qwen-decode-forger-decode-gen-2",
				RequestID: "keep-me",
			}
		})
		md := newForgerTestDeployment()

		makeGen := func(name string, gen int64, hexChar string, q bool, sev workercore.ModelKernelArtifactQuarantineSeverity, reason string) *workercore.ModelKernelArtifact {
			return newNodeStoreKernelArtifact(name, "team-a", hexChar, hexChar, func(k *workercore.ModelKernelArtifact) {
				k.Labels = forgerArtifactLabels(mdf.Name, "decode", gen)
				k.Spec.Source.NodeStore.ForgerRef = workercore.ModelKernelArtifactForgerReference{
					Name: mdf.Name,
					UID:  string(mdf.UID),
				}
				k.Status.Quarantined = q
				k.Status.QuarantineSeverity = sev
				k.Status.QuarantineReason = reason
			})
		}

		// gen-1: Hard tombstone (must NOT be pruned).
		gen1Hard := makeGen("qwen-decode-forger-decode-gen-1", 1, "1", true, workercore.ModelKernelArtifactQuarantineSeverityHard, "KernelLoadError")
		// gen-2: aged Soft artifact named by spec.roles[0].promoteArtifact (MUST be protected).
		gen2Protected := makeGen("qwen-decode-forger-decode-gen-2", 2, "2", true, workercore.ModelKernelArtifactQuarantineSeveritySoft, workercore.ModelDeploymentForgerReasonCanarySLORegression)
		// gen-3: aged unreferenced Soft artifact beyond maxRetainedGenerations=1 (MUST be pruned).
		gen3Soft := makeGen("qwen-decode-forger-decode-gen-3", 3, "3", true, workercore.ModelKernelArtifactQuarantineSeveritySoft, workercore.ModelDeploymentForgerReasonCanarySLORegression)
		// gen-4: newest generation within maxRetainedGenerations=1 (MUST be retained).
		gen4Soft := makeGen("qwen-decode-forger-decode-gen-4", 4, "4", true, workercore.ModelKernelArtifactQuarantineSeveritySoft, workercore.ModelDeploymentForgerReasonCanarySLORegression)

		cli := newForgerTestFakeClient(mdf, md, gen1Hard, gen2Protected, gen3Soft, gen4Soft)
		r := &ModelDeploymentForgerReconciler{Client: cli, APIReader: cli}
		require.NoError(t, r.pruneRetiredKernelArtifacts(context.Background(), mdf, md, "decode"))

		assert.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(gen1Hard), new(workercore.ModelKernelArtifact)),
			"Hard-quarantined artifact must stay unpruned as a key-suppression tombstone")
		assert.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(gen2Protected), new(workercore.ModelKernelArtifact)),
			"artifact named by spec.roles[].promoteArtifact must be protected from pruning")
		assert.Error(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(gen3Soft), new(workercore.ModelKernelArtifact)),
			"unreferenced Soft-quarantined artifact beyond maxRetainedGenerations must be pruned")
		assert.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(gen4Soft), new(workercore.ModelKernelArtifact)),
			"Soft-quarantined artifact within maxRetainedGenerations must be retained")
	})
}

func TestCanaryPodMainContainerCrashPrecision(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		pod       *core.Pod
		wantCrash bool
	}{
		{
			name: "SIGSEGV (exit 139) is fatal Hard crash",
			pod: &core.Pod{
				Status: core.PodStatus{
					Phase: core.PodRunning,
					ContainerStatuses: []core.ContainerStatus{{
						Name:         modelDeploymentMainContainerName,
						RestartCount: 1,
						LastTerminationState: core.ContainerState{
							Terminated: &core.ContainerStateTerminated{ExitCode: 139, Reason: "Error"},
						},
					}},
				},
			},
			wantCrash: true,
		},
		{
			name: "OOMKilled (exit 137 with OOMKilled reason) is fatal Hard crash",
			pod: &core.Pod{
				Status: core.PodStatus{
					Phase: core.PodRunning,
					ContainerStatuses: []core.ContainerStatus{{
						Name:         modelDeploymentMainContainerName,
						RestartCount: 1,
						LastTerminationState: core.ContainerState{
							Terminated: &core.ContainerStateTerminated{ExitCode: 137, Reason: "OOMKilled"},
						},
					}},
				},
			},
			wantCrash: true,
		},
		{
			name: "plain SIGKILL probe timeout (exit 137 without OOMKilled) is NOT Hard crash",
			pod: &core.Pod{
				Status: core.PodStatus{
					Phase: core.PodRunning,
					ContainerStatuses: []core.ContainerStatus{{
						Name:         modelDeploymentMainContainerName,
						RestartCount: 1,
						LastTerminationState: core.ContainerState{
							Terminated: &core.ContainerStateTerminated{ExitCode: 137, Reason: "Error"},
						},
					}},
				},
			},
			wantCrash: false,
		},
		{
			name: "SIGTERM graceful shutdown (exit 143) is NOT Hard crash",
			pod: &core.Pod{
				Status: core.PodStatus{
					Phase: core.PodRunning,
					ContainerStatuses: []core.ContainerStatus{{
						Name:         modelDeploymentMainContainerName,
						RestartCount: 1,
						LastTerminationState: core.ContainerState{
							Terminated: &core.ContainerStateTerminated{ExitCode: 143, Reason: "Error"},
						},
					}},
				},
			},
			wantCrash: false,
		},
		{
			name: "PodFailed from node eviction without container crash is NOT Hard crash",
			pod: &core.Pod{
				Status: core.PodStatus{
					Phase:  core.PodFailed,
					Reason: "Evicted",
				},
			},
			wantCrash: false,
		},
		{
			name: "recovered Running+Ready container after transient crash is NOT Hard crash",
			pod: &core.Pod{
				Status: core.PodStatus{
					Phase: core.PodRunning,
					ContainerStatuses: []core.ContainerStatus{{
						Name:         modelDeploymentMainContainerName,
						Ready:        true,
						RestartCount: 1,
						State:        core.ContainerState{Running: &core.ContainerStateRunning{}},
						LastTerminationState: core.ContainerState{
							Terminated: &core.ContainerStateTerminated{ExitCode: 139, Reason: "Error"},
						},
					}},
				},
			},
			wantCrash: false,
		},
		{
			name: "bare RestartCount without fatal termination is NOT Hard crash",
			pod: &core.Pod{
				Status: core.PodStatus{
					Phase: core.PodRunning,
					ContainerStatuses: []core.ContainerStatus{{
						Name:         modelDeploymentMainContainerName,
						RestartCount: 2,
					}},
				},
			},
			wantCrash: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			_, crashed := canaryPodMainContainerCrash(tc.pod)
			assert.Equal(t, tc.wantCrash, crashed)
		})
	}
}

func TestKernelTopologyDigestIgnoresReplicas(t *testing.T) {
	t.Parallel()

	md2 := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		d.Spec.Roles[0].Replicas = 2
		d.Status.Roles = []workercore.ModelDeploymentRoleStatus{{
			Name: "decode",
			Parallelism: workercore.ModelDeploymentRoleParallelismStatus{
				LoadBalance: workercore.ModelDeploymentLoadBalanceInternal,
				Declared:    workercore.ModelDeploymentParallelismDeclaredStatus{TensorParallel: ptr.To[int32](4)},
			},
		}}
	})
	md4 := md2.DeepCopy()
	md4.Spec.Roles[0].Replicas = 4

	d2 := computeKernelTopologyDigest(md2, &md2.Spec.Roles[0])
	d4 := computeKernelTopologyDigest(md4, &md4.Spec.Roles[0])
	assert.NotEmpty(t, d2)
	assert.Equal(t, d2, d4, "scaling replicas must not invalidate kernel topology digest")

	mdTP8 := md2.DeepCopy()
	mdTP8.Status.Roles[0].Parallelism.Declared.TensorParallel = ptr.To[int32](8)
	dTP8 := computeKernelTopologyDigest(mdTP8, &mdTP8.Spec.Roles[0])
	assert.NotEqual(t, d2, dTP8, "changing TP shard degree must change kernel topology digest")
}

func TestModelDeploymentForger_RepromoteSoftQuarantinedThroughCanarySLOGate(t *testing.T) {
	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	node0 := newForgerTestNode("node-0")
	engineDigest := "sha256:" + strings.Repeat("e", 64)
	curNow := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)

	md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		d.Spec.Engine.Image = "vllm/vllm-openai:v0.19.0@" + engineDigest
		d.Spec.Roles[0].Image = "vllm/vllm-openai:v0.19.0@" + engineDigest
		d.Spec.Roles[0].Replicas = 2
	})

	priorUsage := &workercore.ModelDeploymentForgerGenerationUsage{
		InputTokens:  50000,
		OutputTokens: 12000,
		TotalTokens:  62000,
		ModelCalls:   24,
		CostMicrousd: 1500000,
		WallTimeMs:   1800000,
		Completeness: "complete",
	}

	gen1Name := "qwen-decode-forger-decode-gen-1"
	gen1MKA := newNodeStoreKernelArtifact(gen1Name, "team-a", "a", "b", func(k *workercore.ModelKernelArtifact) {
		k.Labels = forgerArtifactLabels("qwen-decode-forger", "decode", 1)
		k.Annotations = map[string]string{
			forgerTargetDeploymentAnnotationKey:      md.Name,
			forgerVerifiedExecutionModeAnnotationKey: modelforger.VerifiedExecutionModeBrokeredIsolatedWorker,
			forgerEngineImageDigestAnnotationKey:     engineDigest,
			forgerGenerationUsageAnnotationKey:       encodeGenerationUsageAnnotation(priorUsage),
		}
		k.Spec.Source.NodeStore.ForgerRef = workercore.ModelKernelArtifactForgerReference{
			Name: "qwen-decode-forger",
			UID:  "mdf-uid-1",
		}
		k.Spec.Compatibility.KernelKeys = []string{key1}
		k.Status.Quarantined = true
		k.Status.QuarantineSeverity = workercore.ModelKernelArtifactQuarantineSeveritySoft
		k.Status.QuarantineReason = workercore.ModelDeploymentForgerReasonCanarySLORegression
		k.Status.QuarantineMessage = "stale baseline false positive"
		k.Status.Nodes = &workercore.ModelArtifactNodes{Ready: 1}
		k.Status.Conditions = []gpustack.Condition{
			{Type: workercore.ModelKernelArtifactConditionTypeResolved, Status: meta.ConditionTrue, Reason: workercore.ModelKernelArtifactReasonResolved},
			{Type: workercore.ModelKernelArtifactConditionTypePinned, Status: meta.ConditionTrue, Reason: workercore.ModelKernelArtifactReasonPinned},
		}
	})

	nms0 := &workercore.NodeModelStore{
		ObjectMeta: meta.ObjectMeta{Name: "node-0"},
		Spec: workercore.NodeModelStoreSpec{
			PeerSyncEnabled: ptr.To(true),
			Pinned:          []string{gen1MKA.Spec.Source.NodeStore.ManifestDigest},
		},
		Status: workercore.NodeModelStoreStatus{
			Models: []workercore.NodeModelStoreModel{{
				Digest: gen1MKA.Spec.Source.NodeStore.ManifestDigest,
				State:  workercore.NodeModelStoreModelStateReady,
			}},
		},
	}

	lastFin := meta.NewTime(curNow.Add(-30 * time.Second)) // well within 600s probe cooldown
	mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
		f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
		f.Generation = 2
		f.Spec.Probe.CooldownSeconds = 600
		f.Spec.Rollout.SLOGate = &workercore.ModelDeploymentForgerSLOGateSpec{
			Enabled:                  true,
			ObservationWindowSeconds: 60,
			MinSamples:               30,
		}
		f.Spec.Roles[0].PromoteArtifact = &workercore.ModelDeploymentForgerPromoteArtifactSpec{
			Name:      gen1Name,
			RequestID: "retry-after-baseline-fix-1",
		}
		f.Status.Usage = &workercore.ModelDeploymentForgerUsageSummary{
			InputTokens:  50000,
			OutputTokens: 12000,
			TotalTokens:  62000,
			ModelCalls:   24,
			CostMicrousd: 1500000,
			WallTimeMs:   1800000,
			Completeness: "complete",
		}
		f.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
			Name:             "decode",
			Phase:            workercore.ModelDeploymentForgerRolePhaseIdle,
			ActiveGeneration: 1,
			Generations: []workercore.ModelDeploymentForgerGenerationStatus{{
				Generation:     1,
				ArtifactName:   gen1Name,
				ManifestDigest: gen1MKA.Spec.Source.NodeStore.ManifestDigest,
				Outcome:        workercore.ModelDeploymentForgerGenerationOutcomeRolledBack,
				Reason:         workercore.ModelDeploymentForgerReasonCanarySLORegression,
				FinishedAt:     &lastFin,
				Usage:          priorUsage.DeepCopy(),
			}},
		}}
	})

	cli := newForgerTestFakeClient(node0, nms0, md, mdf, gen1MKA)

	mdRec := &ModelDeploymentReconciler{
		Client:    cli,
		APIReader: cli,
		Recorder:  ctrlrecord.NewFakeRecorder(64),
		clock:     func() time.Time { return curNow },
	}
	mdReq := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(md)}
	_, err := mdRec.Reconcile(context.Background(), mdReq)
	require.NoError(t, err)

	var dispatchHitsMu sync.Mutex
	dispatchHits := int64(0)
	sentinelSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		dispatchHitsMu.Lock()
		hits := dispatchHits
		dispatchHitsMu.Unlock()
		switch r.URL.Path {
		case "/gpustack/v1/ready":
			_ = json.NewEncoder(w).Encode(runtimecontrol.ReadyResponse{
				Ready:  true,
				BootID: "boot-1",
			})
		case "/gpustack/v1/runtime_config":
			_ = json.NewEncoder(w).Encode(runtimecontrol.RuntimeConfigState{
				BootID:                 "boot-1",
				Ready:                  true,
				DispatchManifestDigest: gen1MKA.Spec.Source.NodeStore.DispatchManifestDigest,
				LoadedKernelKeys:       []string{key1},
				WorkerRanks: []runtimecontrol.WorkerRankKernelState{{
					WorkerBootID:           "worker-boot-1",
					Rank:                   0,
					DispatchManifestDigest: gen1MKA.Spec.Source.NodeStore.DispatchManifestDigest,
					LoadedKernelKeys:       []string{key1},
					KernelDispatchStats: map[string]runtimecontrol.KernelDispatchStats{
						key1: {
							ApplicableInvocations: 100 + hits,
							GraphBoundReplays:     hits,
						},
					},
				}},
			})
		case "/gpustack/v1/goodput_window":
			_ = json.NewEncoder(w).Encode(runtimecontrol.GoodputWindowResponse{
				WindowSeconds:                    60,
				TotalCompleted:                   60,
				GoodputRequestsPerSecond:         1.0,
				GoodputGenerationTokensPerSecond: 493.61,
				ArrivalRequestsPerSecond:         1.0,
				ErrorRate:                        0.0,
				LatencyQuantile:                  0.95,
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer sentinelSrv.Close()

	admitPods := func() {
		var curMD workercore.ModelDeployment
		require.NoError(t, cli.Get(context.Background(), mdReq.NamespacedName, &curMD))
		var pods core.PodList
		require.NoError(t, cli.List(context.Background(), &pods, ctrlcli.InNamespace("team-a"),
			ctrlcli.MatchingLabels{modelDeploymentLabelKeyName: modelDeploymentLabelValueName}))
		for i := range pods.Items {
			p := pods.Items[i].DeepCopy()
			if p.DeletionTimestamp != nil {
				continue
			}
			ord, ok := modelDeploymentPodOrdinal(p)
			if !ok {
				continue
			}
			if !podIsReady(p) {
				markServingPodReadyEligible(t, cli, p, "node-0", "127.0.0.1", 8000)
			}
			wl := admit(composeReplicaGroup(&curMD, "decode", ord, []*core.Pod{p}))
			var existingWL kueue.Workload
			if getErr := cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(wl), &existingWL); kerrors.IsNotFound(getErr) {
				require.NoError(t, cli.Create(context.Background(), wl))
			} else if getErr == nil {
				wl.ResourceVersion = existingWL.ResourceVersion
				wl.UID = existingWL.UID
				_ = cli.Update(context.Background(), wl)
				_ = cli.Status().Update(context.Background(), wl)
			}
		}
	}
	_, err = mdRec.Reconcile(context.Background(), mdReq)
	require.NoError(t, err)
	admitPods()
	_, err = mdRec.Reconcile(context.Background(), mdReq)
	require.NoError(t, err)

	// Stamp the kernel topology digest (replica-agnostic!) onto gen1MKA, then verify re-promotion
	// still succeeds even after replicas scale from 2 -> 3 before re-promotion.
	var reconciledMD workercore.ModelDeployment
	require.NoError(t, cli.Get(context.Background(), mdReq.NamespacedName, &reconciledMD))
	liveTopoDigest := computeKernelTopologyDigest(&reconciledMD, &reconciledMD.Spec.Roles[0])
	var patchMKA workercore.ModelKernelArtifact
	require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(gen1MKA), &patchMKA))
	patchMKA.Annotations[forgerTopologyDigestAnnotationKey] = liveTopoDigest
	require.NoError(t, cli.Update(context.Background(), &patchMKA))

	mdRec.KernelRuntimeReader = func(
		_ context.Context, _ *workercore.ModelDeployment, _ *workercore.ModelDeploymentRole, pod *core.Pod, _ runtimecontrol.Target,
	) (*ModelDeploymentKernelRuntimeState, error) {
		dispatchHitsMu.Lock()
		hits := dispatchHits
		dispatchHitsMu.Unlock()
		return &ModelDeploymentKernelRuntimeState{
			BootID:                 "boot-" + pod.Name,
			Ready:                  true,
			DispatchManifestDigest: gen1MKA.Spec.Source.NodeStore.DispatchManifestDigest,
			LoadedKernelKeys:       []string{key1},
			WorkerRanks: []runtimecontrol.WorkerRankKernelState{{
				WorkerBootID:           "worker-" + pod.Name,
				Rank:                   0,
				DispatchManifestDigest: gen1MKA.Spec.Source.NodeStore.DispatchManifestDigest,
				LoadedKernelKeys:       []string{key1},
				KernelDispatchStats: map[string]runtimecontrol.KernelDispatchStats{
					key1: {
						ApplicableInvocations: 100 + hits,
						GraphBoundReplays:     hits,
					},
				},
			}},
			GoodputWindow: &runtimecontrol.GoodputWindowResponse{
				WindowSeconds:                    60,
				TotalCompleted:                   60,
				GoodputRequestsPerSecond:         1.0,
				GoodputGenerationTokensPerSecond: 493.61,
				ArrivalRequestsPerSecond:         1.0,
				ErrorRate:                        0.0,
				LatencyQuantile:                  0.95,
			},
		}, nil
	}

	recorder := ctrlrecord.NewFakeRecorder(64)
	forgerRec := &ModelDeploymentForgerReconciler{
		Client:    cli,
		APIReader: cli,
		Recorder:  recorder,
		Now:       func() time.Time { return curNow },
		ResolveSentinelTarget: func(context.Context, *workercore.ModelDeployment, *workercore.ModelDeploymentRole, *core.Pod) (runtimecontrol.Target, error) {
			return parseHTTPTestTarget(sentinelSrv.URL), nil
		},
	}

	startedBefore := testutil.ToFloat64(ForgerRepromotionsTotal.WithLabelValues(forgerRepromotionResultStarted))
	succeededBefore := testutil.ToFloat64(ForgerRepromotionsTotal.WithLabelValues(forgerRepromotionResultSucceeded))

	mdfReq := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}
	_, err = forgerRec.Reconcile(context.Background(), mdfReq)
	require.NoError(t, err)

	// Verify ForgeSandbox was skipped, Soft quarantine cleared, ModelDeployment updated, and PhasePromoting entered.
	var podList core.PodList
	require.NoError(t, cli.List(context.Background(), &podList, ctrlcli.InNamespace("team-a"),
		ctrlcli.MatchingLabels{modelforger.SandboxLabelName: "model-deployment-forger"}))
	assert.Empty(t, podList.Items, "re-promotion must skip ForgeSandbox")

	var gotMKA workercore.ModelKernelArtifact
	require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(gen1MKA), &gotMKA))
	assert.False(t, gotMKA.Status.Quarantined, "Soft quarantine must be cleared")
	assert.Empty(t, gotMKA.Status.QuarantineSeverity)
	assert.Empty(t, gotMKA.Status.QuarantineReason)

	var liveMD workercore.ModelDeployment
	require.NoError(t, cli.Get(context.Background(), mdReq.NamespacedName, &liveMD))
	require.NotNil(t, liveMD.Spec.Roles[0].KernelArtifactRef)
	assert.Equal(t, gen1Name, liveMD.Spec.Roles[0].KernelArtifactRef.Name)

	var liveMDF workercore.ModelDeploymentForger
	require.NoError(t, cli.Get(context.Background(), mdfReq.NamespacedName, &liveMDF))
	rs := findForgerRoleStatus(&liveMDF, "decode")
	require.NotNil(t, rs)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhasePromoting, rs.Phase)
	assert.Equal(t, int64(2), rs.ActiveGeneration)
	assert.Equal(t, gen1Name, rs.ActiveKernelArtifact)
	assert.Empty(t, rs.PreviousKernelArtifact)
	require.NotNil(t, rs.LastPromoteRequest)
	assert.Equal(t, workercore.ModelDeploymentForgerPromoteRequestStatePromoting, rs.LastPromoteRequest.State)
	assert.Equal(t, "retry-after-baseline-fix-1", rs.LastPromoteRequest.RequestID)
	assert.Equal(t, startedBefore+1, testutil.ToFloat64(ForgerRepromotionsTotal.WithLabelValues(forgerRepromotionResultStarted)))

	// Drive slot-1 Canary replacement and verify Canary SLO gate IS enforced (not bypassed by gen-1 RolledBack!).
	_, err = mdRec.Reconcile(context.Background(), mdReq)
	require.NoError(t, err)
	_, err = mdRec.Reconcile(context.Background(), mdReq)
	require.NoError(t, err)
	admitPods()

	// First pass starts CanaryHold on slot 1 (must NOT skip directly to slot 2!).
	_, err = mdRec.Reconcile(context.Background(), mdReq)
	require.NoError(t, err)
	require.NoError(t, cli.Get(context.Background(), mdReq.NamespacedName, &liveMD))
	slot, held := modelDeploymentReplacementSlotsOf(&liveMD).slotFor("decode")
	require.True(t, held, "re-promoted artifact must hold replacement slot 1 for Canary SLO gate")
	require.NotNil(t, slot.CanaryHold, "CanaryHold must be persisted and not bypassed by prior RolledBack history")
	assert.Equal(t, gen1Name, slot.CanaryHold.ArtifactName)

	// Advance clock past observation window with positive forged dispatch hits -> Canary passes!
	dispatchHitsMu.Lock()
	dispatchHits = 500
	dispatchHitsMu.Unlock()
	curNow = curNow.Add(65 * time.Second)

	for range 4 {
		_, err = mdRec.Reconcile(context.Background(), mdReq)
		require.NoError(t, err)
		admitPods()
	}

	// Forger observes convergence and finalizes re-promotion without double-billing LLM usage.
	_, err = forgerRec.Reconcile(context.Background(), mdfReq)
	require.NoError(t, err)

	require.NoError(t, cli.Get(context.Background(), mdfReq.NamespacedName, &liveMDF))
	rs = findForgerRoleStatus(&liveMDF, "decode")
	require.NotNil(t, rs)
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
	assert.Equal(t, gen1Name, rs.ActiveKernelArtifact)
	require.NotNil(t, rs.LastPromoteRequest)
	assert.Equal(t, workercore.ModelDeploymentForgerPromoteRequestStateSucceeded, rs.LastPromoteRequest.State)
	assert.Equal(t, "Promoted", rs.LastPromoteRequest.Reason)
	require.NotNil(t, rs.LastPromoteRequest.CompletedAt)
	require.Len(t, rs.Generations, 1)
	assert.Equal(t, workercore.ModelDeploymentForgerGenerationOutcomePromoted, rs.Generations[0].Outcome)
	assert.Equal(t, workercore.ModelDeploymentForgerReasonRepromoted, rs.Generations[0].Reason)
	assert.Nil(t, rs.Generations[0].Usage, "re-promotion generation must not re-attach sandbox LLM usage")
	require.NotNil(t, liveMDF.Status.Usage)
	assert.Equal(t, int64(62000), liveMDF.Status.Usage.TotalTokens, "cumulative LLM tokens must not be double-billed")
	assert.Equal(t, int64(1500000), liveMDF.Status.Usage.CostMicrousd, "cumulative LLM cost must not be double-billed")
	assert.Equal(t, succeededBefore+1, testutil.ToFloat64(ForgerRepromotionsTotal.WithLabelValues(forgerRepromotionResultSucceeded)))

	// Reconciling again with unchanged spec.roles[0].promoteArtifact must be an idempotent no-op.
	_, err = forgerRec.Reconcile(context.Background(), mdfReq)
	require.NoError(t, err)
	require.NoError(t, cli.Get(context.Background(), mdfReq.NamespacedName, &liveMDF))
	rs = findForgerRoleStatus(&liveMDF, "decode")
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
	assert.Equal(t, int64(2), rs.ActiveGeneration)

	// Bumping requestID for the ALREADY-ACTIVE artifact (with live forger-decision annotation on MD!)
	// must hit AlreadyActive no-op rather than being hijacked into PhasePromoting by recoverDecision.
	alreadyActiveBefore := testutil.ToFloat64(ForgerRepromotionsTotal.WithLabelValues(forgerRepromotionResultAlreadyActive))
	liveMDF.Spec.Roles[0].PromoteArtifact.RequestID = "redundant-already-active-check"
	liveMDF.Generation++
	require.NoError(t, cli.Update(context.Background(), &liveMDF))

	curNow = curNow.Add(2 * time.Hour) // older than failureTimeoutSeconds!
	_, err = forgerRec.Reconcile(context.Background(), mdfReq)
	require.NoError(t, err)

	require.NoError(t, cli.Get(context.Background(), mdfReq.NamespacedName, &liveMDF))
	rs = findForgerRoleStatus(&liveMDF, "decode")
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase,
		"recoverDecision must never force an already-active artifact back into PhasePromoting")
	require.NotNil(t, rs.LastPromoteRequest)
	assert.Equal(t, workercore.ModelDeploymentForgerPromoteRequestStateSucceeded, rs.LastPromoteRequest.State)
	assert.Equal(t, workercore.ModelDeploymentForgerReasonAlreadyActive, rs.LastPromoteRequest.Reason)
	assert.Equal(t, alreadyActiveBefore+1, testutil.ToFloat64(ForgerRepromotionsTotal.WithLabelValues(forgerRepromotionResultAlreadyActive)))
}

func TestModelDeploymentForger_RepromoteFailureReQuarantinesAndRetry(t *testing.T) {
	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	node0 := newForgerTestNode("node-0")
	curNow := time.Date(2026, 12, 22, 11, 0, 0, 0, time.UTC)

	prevName := "qwen-decode-forger-decode-gen-1"
	candName := "qwen-decode-forger-decode-gen-2"
	prevMKA := newNodeStoreKernelArtifact(prevName, "team-a", "1", "a", func(k *workercore.ModelKernelArtifact) {
		k.Spec.Source.NodeStore.ForgerRef = workercore.ModelKernelArtifactForgerReference{Name: "qwen-decode-forger", UID: "mdf-uid-1"}
		k.Spec.Compatibility.KernelKeys = []string{key1}
		k.Status.Nodes = &workercore.ModelArtifactNodes{Ready: 1}
		k.Status.Conditions = []gpustack.Condition{
			{Type: workercore.ModelKernelArtifactConditionTypeResolved, Status: meta.ConditionTrue, Reason: workercore.ModelKernelArtifactReasonResolved},
			{Type: workercore.ModelKernelArtifactConditionTypePinned, Status: meta.ConditionTrue, Reason: workercore.ModelKernelArtifactReasonPinned},
		}
	})
	candMKA := newNodeStoreKernelArtifact(candName, "team-a", "2", "b", func(k *workercore.ModelKernelArtifact) {
		k.Spec.Source.NodeStore.ForgerRef = workercore.ModelKernelArtifactForgerReference{Name: "qwen-decode-forger", UID: "mdf-uid-1"}
		k.Annotations = map[string]string{
			forgerTargetDeploymentAnnotationKey:      "qwen-pd",
			forgerVerifiedExecutionModeAnnotationKey: modelforger.VerifiedExecutionModeBrokeredIsolatedWorker,
		}
		k.Spec.Compatibility.KernelKeys = []string{key1}
		k.Status.Quarantined = true
		k.Status.QuarantineSeverity = workercore.ModelKernelArtifactQuarantineSeveritySoft
		k.Status.QuarantineReason = workercore.ModelDeploymentForgerReasonCanarySLORegression
		k.Status.Nodes = &workercore.ModelArtifactNodes{Ready: 1}
		k.Status.Conditions = []gpustack.Condition{
			{Type: workercore.ModelKernelArtifactConditionTypeResolved, Status: meta.ConditionTrue, Reason: workercore.ModelKernelArtifactReasonResolved},
			{Type: workercore.ModelKernelArtifactConditionTypePinned, Status: meta.ConditionTrue, Reason: workercore.ModelKernelArtifactReasonPinned},
		}
	})
	nms0 := &workercore.NodeModelStore{
		ObjectMeta: meta.ObjectMeta{Name: "node-0"},
		Spec: workercore.NodeModelStoreSpec{
			PeerSyncEnabled: ptr.To(true),
			Pinned:          []string{prevMKA.Spec.Source.NodeStore.ManifestDigest, candMKA.Spec.Source.NodeStore.ManifestDigest},
		},
		Status: workercore.NodeModelStoreStatus{
			Models: []workercore.NodeModelStoreModel{
				{Digest: prevMKA.Spec.Source.NodeStore.ManifestDigest, State: workercore.NodeModelStoreModelStateReady},
				{Digest: candMKA.Spec.Source.NodeStore.ManifestDigest, State: workercore.NodeModelStoreModelStateReady},
			},
		},
	}

	md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		d.Spec.Roles[0].Replicas = 1
		d.Spec.Roles[0].KernelArtifactRef = &core.LocalObjectReference{Name: prevName}
	})
	leaderPod := &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Namespace: "team-a",
			Name:      "qwen-pd-decode-0",
			UID:       "pod-decode-0",
			Labels: map[string]string{
				modelDeploymentLabelKeyName:             modelDeploymentLabelValueName,
				modelDeploymentLabelKeyInstance:         md.Name,
				modelDeploymentLabelKeyComponent:        "decode",
				modelDeploymentReplicaOrdinalLabel:      "0",
				modelDeploymentLabelKeyEndpointEligible: modelDeploymentEndpointEligibleValue,
			},
		},
		Spec: core.PodSpec{
			NodeName: "node-0",
			Containers: []core.Container{{
				Name:  modelDeploymentMainContainerName,
				Image: "vllm/vllm-openai:v0.19.0",
			}},
		},
		Status: core.PodStatus{
			Phase: core.PodRunning,
			PodIP: "10.0.0.1",
			Conditions: []core.PodCondition{{
				Type:   core.PodReady,
				Status: core.ConditionTrue,
			}},
		},
	}

	mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
		f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
		f.Spec.Rollout.FailureTimeoutSeconds = 60
		f.Spec.Roles[0].PromoteArtifact = &workercore.ModelDeploymentForgerPromoteArtifactSpec{
			Name:      candName,
			RequestID: "retry-1",
		}
		f.Status.Roles = []workercore.ModelDeploymentForgerRoleStatus{{
			Name:                 "decode",
			Phase:                workercore.ModelDeploymentForgerRolePhaseIdle,
			ActiveGeneration:     2,
			ActiveKernelArtifact: prevName,
		}}
	})

	cli := newForgerTestFakeClient(node0, nms0, md, leaderPod, prevMKA, candMKA, mdf)
	forgerRec := &ModelDeploymentForgerReconciler{
		Client:    cli,
		APIReader: cli,
		Recorder:  ctrlrecord.NewFakeRecorder(64),
		Now:       func() time.Time { return curNow },
	}
	mdfReq := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}

	// 1. Start re-promotion (retry-1): preserves prevName in PreviousKernelArtifact.
	_, err := forgerRec.Reconcile(context.Background(), mdfReq)
	require.NoError(t, err)

	var liveMDF workercore.ModelDeploymentForger
	require.NoError(t, cli.Get(context.Background(), mdfReq.NamespacedName, &liveMDF))
	rs := findForgerRoleStatus(&liveMDF, "decode")
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhasePromoting, rs.Phase)
	assert.Equal(t, prevName, rs.PreviousKernelArtifact)
	assert.Equal(t, candName, rs.ActiveKernelArtifact)

	// 2. Timeout without pod crash -> Soft rollback to prevName, LastPromoteRequest=RolledBack.
	curNow = curNow.Add(65 * time.Second)
	_, err = forgerRec.Reconcile(context.Background(), mdfReq)
	require.NoError(t, err)

	var liveMD workercore.ModelDeployment
	require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(md), &liveMD))
	require.NotNil(t, liveMD.Spec.Roles[0].KernelArtifactRef)
	assert.Equal(t, prevName, liveMD.Spec.Roles[0].KernelArtifactRef.Name, "rollback must restore previousKernelArtifact")

	var gotCand workercore.ModelKernelArtifact
	require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(candMKA), &gotCand))
	assert.True(t, gotCand.Status.Quarantined)
	assert.Equal(t, workercore.ModelKernelArtifactQuarantineSeveritySoft, gotCand.Status.QuarantineSeverity)
	assert.Equal(t, "RolloutTimeout", gotCand.Status.QuarantineReason)

	require.NoError(t, cli.Get(context.Background(), mdfReq.NamespacedName, &liveMDF))
	rs = findForgerRoleStatus(&liveMDF, "decode")
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
	assert.Equal(t, prevName, rs.ActiveKernelArtifact)
	require.NotNil(t, rs.LastPromoteRequest)
	assert.Equal(t, workercore.ModelDeploymentForgerPromoteRequestStateRolledBack, rs.LastPromoteRequest.State)
	assert.Equal(t, "RolloutTimeout", rs.LastPromoteRequest.Reason)

	// 3. Reconciling again with same requestID does not loop.
	_, err = forgerRec.Reconcile(context.Background(), mdfReq)
	require.NoError(t, err)
	require.NoError(t, cli.Get(context.Background(), mdfReq.NamespacedName, &liveMDF))
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, findForgerRoleStatus(&liveMDF, "decode").Phase)

	// 4. Bump requestID to retry-2 -> re-enters PhasePromoting; then simulate Canary Pod SIGSEGV -> Hard quarantine!
	liveMDF.Spec.Roles[0].PromoteArtifact.RequestID = "retry-2"
	liveMDF.Generation++
	require.NoError(t, cli.Update(context.Background(), &liveMDF))

	_, err = forgerRec.Reconcile(context.Background(), mdfReq)
	require.NoError(t, err)
	require.NoError(t, cli.Get(context.Background(), mdfReq.NamespacedName, &liveMDF))
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhasePromoting, findForgerRoleStatus(&liveMDF, "decode").Phase)

	rkRender := buildModelDeploymentKernelRenderWithContext(context.Background(), &gotCand, workercore.ModelDeploymentKernelDeliveryNode)
	vols, _ := rkRender.volumes(false)
	crashedPod := &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Namespace: "team-a",
			Name:      "qwen-pd-decode-canary-crash",
			UID:       "pod-canary-crash",
			Labels: map[string]string{
				modelDeploymentLabelKeyName:        modelDeploymentLabelValueName,
				modelDeploymentLabelKeyInstance:    md.Name,
				modelDeploymentLabelKeyComponent:   "decode",
				modelDeploymentReplicaOrdinalLabel: "1",
			},
		},
		Spec: core.PodSpec{
			NodeName: "node-0",
			Volumes:  vols,
			Containers: []core.Container{{
				Name:  modelDeploymentMainContainerName,
				Image: "vllm/vllm-openai:v0.19.0",
			}},
		},
		Status: core.PodStatus{
			Phase: core.PodRunning,
			ContainerStatuses: []core.ContainerStatus{{
				Name:         modelDeploymentMainContainerName,
				RestartCount: 1,
				LastTerminationState: core.ContainerState{
					Terminated: &core.ContainerStateTerminated{
						ExitCode: 139,
						Reason:   "Error",
					},
				},
			}},
		},
	}
	require.NoError(t, cli.Create(context.Background(), crashedPod))

	_, err = forgerRec.Reconcile(context.Background(), mdfReq)
	require.NoError(t, err)

	require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(candMKA), &gotCand))
	assert.True(t, gotCand.Status.Quarantined)
	assert.Equal(t, workercore.ModelKernelArtifactQuarantineSeverityHard, gotCand.Status.QuarantineSeverity)
	assert.Equal(t, workercore.ModelDeploymentForgerReasonCanaryPodCrash, gotCand.Status.QuarantineReason)

	// 5. Retrying with retry-3 is now rejected as HardQuarantined!
	require.NoError(t, cli.Get(context.Background(), mdfReq.NamespacedName, &liveMDF))
	liveMDF.Spec.Roles[0].PromoteArtifact.RequestID = "retry-3"
	liveMDF.Generation++
	require.NoError(t, cli.Update(context.Background(), &liveMDF))

	_, err = forgerRec.Reconcile(context.Background(), mdfReq)
	require.NoError(t, err)

	require.NoError(t, cli.Get(context.Background(), mdfReq.NamespacedName, &liveMDF))
	rs = findForgerRoleStatus(&liveMDF, "decode")
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
	require.NotNil(t, rs.LastPromoteRequest)
	assert.Equal(t, workercore.ModelDeploymentForgerPromoteRequestStateRejected, rs.LastPromoteRequest.State)
	assert.Equal(t, workercore.ModelDeploymentForgerReasonHardQuarantined, rs.LastPromoteRequest.Reason)
}

func TestModelDeploymentForger_RepromotePinWaitPreservesSoftQuarantineAndTimesOut(t *testing.T) {
	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	node0 := newForgerTestNode("node-0")
	curNow := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	mka := newNodeStoreKernelArtifact("qwen-decode-forger-decode-gen-1", "team-a", "a", "b", func(k *workercore.ModelKernelArtifact) {
		k.Spec.Source.NodeStore.ForgerRef = workercore.ModelKernelArtifactForgerReference{Name: "qwen-decode-forger", UID: "mdf-uid-1"}
		k.Annotations = map[string]string{
			forgerTargetDeploymentAnnotationKey:      "qwen-pd",
			forgerVerifiedExecutionModeAnnotationKey: modelforger.VerifiedExecutionModeBrokeredIsolatedWorker,
		}
		k.Spec.Compatibility.KernelKeys = []string{key1}
		k.Status.Quarantined = true
		k.Status.QuarantineSeverity = workercore.ModelKernelArtifactQuarantineSeveritySoft
		k.Status.QuarantineReason = workercore.ModelDeploymentForgerReasonCanarySLORegression
		k.Status.Nodes = &workercore.ModelArtifactNodes{Ready: 1}
		k.Status.Conditions = []gpustack.Condition{
			{Type: workercore.ModelKernelArtifactConditionTypeResolved, Status: meta.ConditionTrue, Reason: workercore.ModelKernelArtifactReasonResolved},
			{Type: workercore.ModelKernelArtifactConditionTypePinned, Status: meta.ConditionFalse, Reason: workercore.ModelKernelArtifactReasonUnpinned},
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
	md := newForgerTestDeployment()
	leaderPod := &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Namespace: "team-a",
			Name:      "qwen-pd-decode-0",
			UID:       "pod-decode-0",
			Labels: map[string]string{
				modelDeploymentLabelKeyName:             modelDeploymentLabelValueName,
				modelDeploymentLabelKeyInstance:         md.Name,
				modelDeploymentLabelKeyComponent:        "decode",
				modelDeploymentReplicaOrdinalLabel:      "0",
				modelDeploymentLabelKeyEndpointEligible: modelDeploymentEndpointEligibleValue,
			},
		},
		Spec:   core.PodSpec{NodeName: "node-0"},
		Status: core.PodStatus{Phase: core.PodRunning, PodIP: "10.0.0.1", Conditions: []core.PodCondition{{Type: core.PodReady, Status: core.ConditionTrue}}},
	}
	mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
		f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
		f.Spec.Rollout.FailureTimeoutSeconds = 60
		f.Spec.Roles[0].PromoteArtifact = &workercore.ModelDeploymentForgerPromoteArtifactSpec{
			Name:      mka.Name,
			RequestID: "pin-wait-1",
		}
	})

	cli := newForgerTestFakeClient(node0, nms0, md, leaderPod, mka, mdf)
	rec := &ModelDeploymentForgerReconciler{Client: cli, APIReader: cli, Recorder: ctrlrecord.NewFakeRecorder(16), Now: func() time.Time { return curNow }}
	mdfReq := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}

	// Pass 1: Pinned=False -> waits WITHOUT clearing Soft quarantine prematurely!
	res, err := rec.Reconcile(context.Background(), mdfReq)
	require.NoError(t, err)
	assert.Equal(t, forgerDefaultPollInterval, res.RequeueAfter)

	var gotMKA workercore.ModelKernelArtifact
	require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(mka), &gotMKA))
	assert.True(t, gotMKA.Status.Quarantined, "Soft quarantine must remain intact while waiting for Pinned=True")

	// Pass 2: exceeding failureTimeoutSeconds while still unpinned rejects with PinTimeout!
	curNow = curNow.Add(65 * time.Second)
	_, err = rec.Reconcile(context.Background(), mdfReq)
	require.NoError(t, err)

	var gotMDF workercore.ModelDeploymentForger
	require.NoError(t, cli.Get(context.Background(), mdfReq.NamespacedName, &gotMDF))
	rs := findForgerRoleStatus(&gotMDF, "decode")
	require.NotNil(t, rs.LastPromoteRequest)
	assert.Equal(t, workercore.ModelDeploymentForgerPromoteRequestStateRejected, rs.LastPromoteRequest.State)
	assert.Equal(t, "PinTimeout", rs.LastPromoteRequest.Reason)

	// Pass 3: once Pinned=True and user retries with new requestID -> clears Soft quarantine and enters Promoting!
	gotMKA.Status.Conditions = []gpustack.Condition{
		{Type: workercore.ModelKernelArtifactConditionTypeResolved, Status: meta.ConditionTrue, Reason: workercore.ModelKernelArtifactReasonResolved},
		{Type: workercore.ModelKernelArtifactConditionTypePinned, Status: meta.ConditionTrue, Reason: workercore.ModelKernelArtifactReasonPinned},
	}
	require.NoError(t, cli.Status().Update(context.Background(), &gotMKA))
	gotMDF.Spec.Roles[0].PromoteArtifact.RequestID = "pin-wait-2"
	gotMDF.Generation++
	require.NoError(t, cli.Update(context.Background(), &gotMDF))

	_, err = rec.Reconcile(context.Background(), mdfReq)
	require.NoError(t, err)

	require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(mka), &gotMKA))
	assert.False(t, gotMKA.Status.Quarantined)
	require.NoError(t, cli.Get(context.Background(), mdfReq.NamespacedName, &gotMDF))
	rs = findForgerRoleStatus(&gotMDF, "decode")
	assert.Equal(t, workercore.ModelDeploymentForgerRolePhasePromoting, rs.Phase)
}

func TestModelDeploymentForger_RepromotePreflightRejections(t *testing.T) {
	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	node0 := newForgerTestNode("node-0")
	node1 := newForgerTestNode("node-1")
	engineDigestA := "sha256:" + strings.Repeat("a", 64)
	engineDigestB := "sha256:" + strings.Repeat("b", 64)
	curNow := time.Date(2026, 12, 22, 13, 0, 0, 0, time.UTC)

	baseMD := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
		d.Spec.Engine.Image = "vllm/vllm-openai:v0.19.0@" + engineDigestA
		d.Spec.Roles[0].Image = "vllm/vllm-openai:v0.19.0@" + engineDigestA
	})
	validTopoDigest := computeKernelTopologyDigest(baseMD, &baseMD.Spec.Roles[0])

	newValidMKA := func(mutate ...func(*workercore.ModelKernelArtifact)) *workercore.ModelKernelArtifact {
		m := newNodeStoreKernelArtifact("qwen-decode-forger-decode-gen-1", "team-a", "c", "d", func(k *workercore.ModelKernelArtifact) {
			k.Spec.Source.NodeStore.ForgerRef = workercore.ModelKernelArtifactForgerReference{
				Name: "qwen-decode-forger",
				UID:  "mdf-uid-1",
			}
			k.Annotations = map[string]string{
				forgerTargetDeploymentAnnotationKey:      baseMD.Name,
				forgerVerifiedExecutionModeAnnotationKey: modelforger.VerifiedExecutionModeBrokeredIsolatedWorker,
				forgerTopologyDigestAnnotationKey:        validTopoDigest,
				forgerEngineImageDigestAnnotationKey:     engineDigestA,
			}
			k.Spec.Compatibility.KernelKeys = []string{key1}
			k.Status.Nodes = &workercore.ModelArtifactNodes{Ready: 1}
			k.Status.Conditions = []gpustack.Condition{
				{Type: workercore.ModelKernelArtifactConditionTypeResolved, Status: meta.ConditionTrue, Reason: workercore.ModelKernelArtifactReasonResolved},
				{Type: workercore.ModelKernelArtifactConditionTypePinned, Status: meta.ConditionTrue, Reason: workercore.ModelKernelArtifactReasonPinned},
			}
		})
		for _, fn := range mutate {
			fn(m)
		}
		return m
	}

	cases := []struct {
		name       string
		mode       workercore.ModelDeploymentForgerMode
		includeMKA bool
		mutateMD   func(*workercore.ModelDeployment)
		mutateMKA  func(*workercore.ModelKernelArtifact)
		extraObjs  []ctrlcli.Object
		wantReason string
	}{
		{
			name:       "Shadow mode rejected as ModeNotActive",
			mode:       workercore.ModelDeploymentForgerModeShadow,
			includeMKA: true,
			wantReason: workercore.ModelDeploymentForgerReasonModeNotActive,
		},
		{
			name:       "missing artifact rejected as ArtifactNotFound",
			mode:       workercore.ModelDeploymentForgerModeActive,
			includeMKA: false,
			wantReason: forgerReasonArtifactNotFound,
		},
		{
			name:       "non-nodeStore huggingFace artifact rejected as UnsupportedSource",
			mode:       workercore.ModelDeploymentForgerModeActive,
			includeMKA: true,
			mutateMKA: func(k *workercore.ModelKernelArtifact) {
				k.Spec.Source.NodeStore = nil
				k.Spec.Source.HuggingFace = &workercore.ModelArtifactHubSource{
					Repository: "org/unverified-kernels",
					Revision:   strings.Repeat("a", 40),
				}
			},
			wantReason: workercore.ModelKernelArtifactReasonUnsupportedSource,
		},
		{
			name:       "artifact from another forger rejected via immutable ForgerRef",
			mode:       workercore.ModelDeploymentForgerModeActive,
			includeMKA: true,
			mutateMKA: func(k *workercore.ModelKernelArtifact) {
				k.Spec.Source.NodeStore.ForgerRef.Name = "other-forger"
			},
			wantReason: workercore.ModelDeploymentForgerReasonTargetDeploymentMismatch,
		},
		{
			name:       "Hard-quarantined artifact rejected",
			mode:       workercore.ModelDeploymentForgerModeActive,
			includeMKA: true,
			mutateMKA: func(k *workercore.ModelKernelArtifact) {
				k.Status.Quarantined = true
				k.Status.QuarantineSeverity = workercore.ModelKernelArtifactQuarantineSeverityHard
				k.Status.QuarantineReason = "UnsupportedKernelArtifact"
			},
			wantReason: workercore.ModelDeploymentForgerReasonHardQuarantined,
		},
		{
			name:       "DevOnly artifact rejected",
			mode:       workercore.ModelDeploymentForgerModeActive,
			includeMKA: true,
			mutateMKA: func(k *workercore.ModelKernelArtifact) {
				k.Annotations[forgerVerifiedExecutionModeAnnotationKey] = modelforger.VerifiedExecutionModeDevOnly
			},
			wantReason: workercore.ModelDeploymentForgerReasonUnverifiedRunnerPromotionBlocked,
		},
		{
			name:       "missing verified-execution-mode annotation fails closed",
			mode:       workercore.ModelDeploymentForgerModeActive,
			includeMKA: true,
			mutateMKA: func(k *workercore.ModelKernelArtifact) {
				delete(k.Annotations, forgerVerifiedExecutionModeAnnotationKey)
			},
			wantReason: workercore.ModelDeploymentForgerReasonUnverifiedRunnerPromotionBlocked,
		},
		{
			name:       "different target deployment artifact rejected",
			mode:       workercore.ModelDeploymentForgerModeActive,
			includeMKA: true,
			mutateMKA: func(k *workercore.ModelKernelArtifact) {
				k.Annotations[forgerTargetDeploymentAnnotationKey] = "other-deployment"
			},
			wantReason: workercore.ModelDeploymentForgerReasonTargetDeploymentMismatch,
		},
		{
			name:       "SourceLost artifact rejected",
			mode:       workercore.ModelDeploymentForgerModeActive,
			includeMKA: true,
			mutateMKA: func(k *workercore.ModelKernelArtifact) {
				k.Status.Conditions = []gpustack.Condition{{
					Type:   workercore.ModelKernelArtifactConditionTypeResolved,
					Status: meta.ConditionFalse,
					Reason: workercore.ModelKernelArtifactReasonSourceLost,
				}}
			},
			wantReason: workercore.ModelKernelArtifactReasonSourceLost,
		},
		{
			name:       "zero ready nodes rejected as SourceLost",
			mode:       workercore.ModelDeploymentForgerModeActive,
			includeMKA: true,
			mutateMKA: func(k *workercore.ModelKernelArtifact) {
				k.Status.Nodes = &workercore.ModelArtifactNodes{Ready: 0}
			},
			wantReason: workercore.ModelKernelArtifactReasonSourceLost,
		},
		{
			name:       "PeerSyncDisabled on consumer node rejected",
			mode:       workercore.ModelDeploymentForgerModeActive,
			includeMKA: true,
			extraObjs: []ctrlcli.Object{
				node1,
				&workercore.NodeModelStore{
					ObjectMeta: meta.ObjectMeta{Name: "node-1"},
					Spec:       workercore.NodeModelStoreSpec{PeerSyncEnabled: ptr.To(false)},
				},
			},
			wantReason: workercore.ModelDeploymentForgerReasonPeerSyncDisabled,
		},
		{
			name:       "engine minor version mismatch rejected",
			mode:       workercore.ModelDeploymentForgerModeActive,
			includeMKA: true,
			mutateMKA: func(k *workercore.ModelKernelArtifact) {
				k.Spec.Compatibility.EngineVersion = "0.18"
			},
			wantReason: workercore.ModelDeploymentForgerReasonCompatibilityMismatch,
		},
		{
			name:       "architecture mismatch rejected",
			mode:       workercore.ModelDeploymentForgerModeActive,
			includeMKA: true,
			mutateMKA: func(k *workercore.ModelKernelArtifact) {
				k.Spec.Compatibility.Architecture = "sm_80"
			},
			wantReason: workercore.ModelDeploymentForgerReasonCompatibilityMismatch,
		},
		{
			name:       "topology digest mismatch rejected",
			mode:       workercore.ModelDeploymentForgerModeActive,
			includeMKA: true,
			mutateMKA: func(k *workercore.ModelKernelArtifact) {
				k.Annotations[forgerTopologyDigestAnnotationKey] = "sha256:" + strings.Repeat("9", 64)
			},
			wantReason: workercore.ModelDeploymentForgerReasonTopologyMismatch,
		},
		{
			name:       "engine image digest mismatch rejected",
			mode:       workercore.ModelDeploymentForgerModeActive,
			includeMKA: true,
			mutateMKA: func(k *workercore.ModelKernelArtifact) {
				k.Annotations[forgerEngineImageDigestAnnotationKey] = engineDigestB
			},
			wantReason: workercore.ModelDeploymentForgerReasonEngineImageDigestMismatch,
		},
		{
			name:       "unresolvable current engine image digest fails closed",
			mode:       workercore.ModelDeploymentForgerModeActive,
			includeMKA: true,
			mutateMD: func(d *workercore.ModelDeployment) {
				d.Spec.Engine.Image = "vllm/vllm-openai:v0.19.0"
				d.Spec.Roles[0].Image = "vllm/vllm-openai:v0.19.0"
			},
			wantReason: workercore.ModelDeploymentForgerReasonEngineImageDigestMismatch,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			md := baseMD.DeepCopy()
			if tc.mutateMD != nil {
				tc.mutateMD(md)
			}
			leaderPod := &core.Pod{
				ObjectMeta: meta.ObjectMeta{
					Namespace: "team-a",
					Name:      "qwen-pd-decode-0",
					UID:       "pod-decode-0",
					Labels: map[string]string{
						modelDeploymentLabelKeyName:             modelDeploymentLabelValueName,
						modelDeploymentLabelKeyInstance:         md.Name,
						modelDeploymentLabelKeyComponent:        "decode",
						modelDeploymentReplicaOrdinalLabel:      "0",
						modelDeploymentLabelKeyEndpointEligible: modelDeploymentEndpointEligibleValue,
					},
				},
				Spec:   core.PodSpec{NodeName: "node-0"},
				Status: core.PodStatus{Phase: core.PodRunning, PodIP: "10.0.0.1", Conditions: []core.PodCondition{{Type: core.PodReady, Status: core.ConditionTrue}}},
			}
			mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
				f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
				f.Spec.Mode = tc.mode
				f.Spec.Roles[0].PromoteArtifact = &workercore.ModelDeploymentForgerPromoteArtifactSpec{
					Name:      "qwen-decode-forger-decode-gen-1",
					RequestID: "req-1",
				}
			})

			var mka *workercore.ModelKernelArtifact
			objs := []ctrlcli.Object{node0, md, leaderPod, mdf}
			if tc.includeMKA {
				if tc.mutateMKA != nil {
					mka = newValidMKA(tc.mutateMKA)
				} else {
					mka = newValidMKA()
				}
				objs = append(objs, mka)
				if mka.Spec.Source.NodeStore != nil {
					objs = append(objs, &workercore.NodeModelStore{
						ObjectMeta: meta.ObjectMeta{Name: "node-0"},
						Spec: workercore.NodeModelStoreSpec{
							PeerSyncEnabled: ptr.To(true),
							Pinned:          []string{mka.Spec.Source.NodeStore.ManifestDigest},
						},
						Status: workercore.NodeModelStoreStatus{
							Models: []workercore.NodeModelStoreModel{{
								Digest: mka.Spec.Source.NodeStore.ManifestDigest,
								State:  workercore.NodeModelStoreModelStateReady,
							}},
						},
					})
				}
			}
			objs = append(objs, tc.extraObjs...)

			cli := newForgerTestFakeClient(objs...)
			rec := &ModelDeploymentForgerReconciler{
				Client:    cli,
				APIReader: cli,
				Recorder:  ctrlrecord.NewFakeRecorder(16),
				Now:       func() time.Time { return curNow },
			}
			mdfReq := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}
			_, err := rec.Reconcile(context.Background(), mdfReq)
			require.NoError(t, err)

			var gotMDF workercore.ModelDeploymentForger
			require.NoError(t, cli.Get(context.Background(), mdfReq.NamespacedName, &gotMDF))
			rs := findForgerRoleStatus(&gotMDF, "decode")
			require.NotNil(t, rs)
			assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
			require.NotNil(t, rs.LastPromoteRequest)
			assert.Equal(t, workercore.ModelDeploymentForgerPromoteRequestStateRejected, rs.LastPromoteRequest.State)
			assert.Equal(t, tc.wantReason, rs.LastPromoteRequest.Reason)

			var liveMD workercore.ModelDeployment
			require.NoError(t, cli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(md), &liveMD))
			assert.Nil(t, liveMD.Spec.Roles[0].KernelArtifactRef, "rejected promoteArtifact must never mutate ModelDeployment")
		})
	}
}

func parseHTTPTestTarget(rawURL string) runtimecontrol.Target {
	trimmed := strings.TrimPrefix(rawURL, "http://")
	host, portStr, _ := strings.Cut(trimmed, ":")
	port := 80
	if portStr != "" {
		if parsed, err := strconv.Atoi(portStr); err == nil {
			port = parsed
		}
	}
	return runtimecontrol.Target{
		Scheme: "http",
		Host:   host,
		Port:   port,
	}
}

func TestModelDeploymentForger_RepromoteRestoreSoftQuarantineOnCommitReject(t *testing.T) {
	key1 := buildTestKernelKey(t, modelkernelkey.OpFamilyRMSNorm, 4096)
	node0 := newForgerTestNode("node-0")
	curNow := time.Date(2026, 12, 22, 14, 0, 0, 0, time.UTC)

	newFixture := func() (*workercore.ModelDeployment, *workercore.ModelKernelArtifact, *workercore.ModelDeploymentForger, []ctrlcli.Object) {
		mka := newNodeStoreKernelArtifact("qwen-decode-forger-decode-gen-1", "team-a", "a", "b", func(k *workercore.ModelKernelArtifact) {
			k.Spec.Source.NodeStore.ForgerRef = workercore.ModelKernelArtifactForgerReference{
				Name: "qwen-decode-forger",
				UID:  "mdf-uid-1",
			}
			k.Annotations = map[string]string{
				forgerTargetDeploymentAnnotationKey:      "qwen-pd",
				forgerVerifiedExecutionModeAnnotationKey: modelforger.VerifiedExecutionModeBrokeredIsolatedWorker,
			}
			k.Spec.Compatibility.KernelKeys = []string{key1}
			k.Status.Quarantined = true
			k.Status.QuarantineSeverity = workercore.ModelKernelArtifactQuarantineSeveritySoft
			k.Status.QuarantineReason = workercore.ModelDeploymentForgerReasonCanarySLORegression
			k.Status.QuarantineMessage = "stale baseline"
			k.Status.Nodes = &workercore.ModelArtifactNodes{Ready: 1}
			k.Status.Conditions = []gpustack.Condition{
				{Type: workercore.ModelKernelArtifactConditionTypeResolved, Status: meta.ConditionTrue, Reason: workercore.ModelKernelArtifactReasonResolved},
				{Type: workercore.ModelKernelArtifactConditionTypePinned, Status: meta.ConditionTrue, Reason: workercore.ModelKernelArtifactReasonPinned},
			}
		})
		nms0 := &workercore.NodeModelStore{
			ObjectMeta: meta.ObjectMeta{Name: "node-0"},
			Spec: workercore.NodeModelStoreSpec{
				PeerSyncEnabled: ptr.To(true),
				Pinned:          []string{mka.Spec.Source.NodeStore.ManifestDigest},
			},
			Status: workercore.NodeModelStoreStatus{
				Models: []workercore.NodeModelStoreModel{{
					Digest: mka.Spec.Source.NodeStore.ManifestDigest,
					State:  workercore.NodeModelStoreModelStateReady,
				}},
			},
		}
		md := newForgerTestDeployment()
		leaderPod := &core.Pod{
			ObjectMeta: meta.ObjectMeta{
				Namespace: "team-a",
				Name:      "qwen-pd-decode-0",
				UID:       "pod-decode-0",
				Labels: map[string]string{
					modelDeploymentLabelKeyName:             modelDeploymentLabelValueName,
					modelDeploymentLabelKeyInstance:         md.Name,
					modelDeploymentLabelKeyComponent:        "decode",
					modelDeploymentReplicaOrdinalLabel:      "0",
					modelDeploymentLabelKeyEndpointEligible: modelDeploymentEndpointEligibleValue,
				},
			},
			Spec:   core.PodSpec{NodeName: "node-0"},
			Status: core.PodStatus{Phase: core.PodRunning, PodIP: "10.0.0.1", Conditions: []core.PodCondition{{Type: core.PodReady, Status: core.ConditionTrue}}},
		}
		mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
			f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
			f.Spec.Roles[0].PromoteArtifact = &workercore.ModelDeploymentForgerPromoteArtifactSpec{
				Name:      mka.Name,
				RequestID: "commit-reject-1",
			}
		})
		return md, mka, mdf, []ctrlcli.Object{node0, nms0, md, leaderPod, mka, mdf}
	}

	t.Run("Invalid commit restores Soft quarantine and records terminal Rejected", func(t *testing.T) {
		_, mka, mdf, objs := newFixture()
		baseCli := newForgerTestFakeClient(objs...)
		var mkaStatusUpdates int
		cli := ctrlinterceptor.NewClient(baseCli.(ctrlcli.WithWatch), ctrlinterceptor.Funcs{
			Update: func(ctx context.Context, c ctrlcli.WithWatch, obj ctrlcli.Object, opts ...ctrlcli.UpdateOption) error {
				if mdObj, ok := obj.(*workercore.ModelDeployment); ok &&
					len(mdObj.Spec.Roles) > 0 && mdObj.Spec.Roles[0].KernelArtifactRef != nil {
					return kerrors.NewInvalid(
						schema.GroupKind{Group: workercore.GroupName, Kind: "ModelDeployment"},
						mdObj.Name,
						field.ErrorList{field.Invalid(field.NewPath("spec", "roles").Index(0).Child("kernelArtifactRef"), mka.Name, "webhook rejected")},
					)
				}
				return c.Update(ctx, obj, opts...)
			},
			SubResourceUpdate: func(ctx context.Context, c ctrlcli.Client, subResourceName string, obj ctrlcli.Object, opts ...ctrlcli.SubResourceUpdateOption) error {
				if _, ok := obj.(*workercore.ModelKernelArtifact); ok && subResourceName == "status" {
					mkaStatusUpdates++
					// Inject a single conflict on the first restore attempt to verify retry succeeds.
					if mkaStatusUpdates == 2 {
						return kerrors.NewConflict(schema.GroupResource{Group: workercore.GroupName, Resource: "modelkernelartifacts"}, mka.Name, errors.New("conflict"))
					}
				}
				return c.SubResource(subResourceName).Update(ctx, obj, opts...)
			},
		})
		rec := &ModelDeploymentForgerReconciler{Client: cli, APIReader: cli, Recorder: ctrlrecord.NewFakeRecorder(16), Now: func() time.Time { return curNow }}
		mdfReq := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}
		_, err := rec.Reconcile(context.Background(), mdfReq)
		require.NoError(t, err)

		var gotMKA workercore.ModelKernelArtifact
		require.NoError(t, baseCli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(mka), &gotMKA))
		assert.True(t, gotMKA.Status.Quarantined, "Soft quarantine must be restored after Invalid commit rejection")
		assert.Equal(t, workercore.ModelKernelArtifactQuarantineSeveritySoft, gotMKA.Status.QuarantineSeverity)
		assert.Equal(t, workercore.ModelDeploymentForgerReasonCanarySLORegression, gotMKA.Status.QuarantineReason)

		var gotMDF workercore.ModelDeploymentForger
		require.NoError(t, baseCli.Get(context.Background(), mdfReq.NamespacedName, &gotMDF))
		rs := findForgerRoleStatus(&gotMDF, "decode")
		require.NotNil(t, rs.LastPromoteRequest)
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
		assert.Equal(t, workercore.ModelDeploymentForgerPromoteRequestStateRejected, rs.LastPromoteRequest.State)
		assert.Equal(t, "PromotionRejected", rs.LastPromoteRequest.Reason)
	})

	t.Run("restore failure requeues and next reconcile re-quarantines Soft and unwinds Promoting to Rejected", func(t *testing.T) {
		_, mka, mdf, objs := newFixture()
		baseCli := newForgerTestFakeClient(objs...)
		var mkaStatusUpdates int
		failRestore := true
		cli := ctrlinterceptor.NewClient(baseCli.(ctrlcli.WithWatch), ctrlinterceptor.Funcs{
			Update: func(ctx context.Context, c ctrlcli.WithWatch, obj ctrlcli.Object, opts ...ctrlcli.UpdateOption) error {
				if mdObj, ok := obj.(*workercore.ModelDeployment); ok &&
					len(mdObj.Spec.Roles) > 0 && mdObj.Spec.Roles[0].KernelArtifactRef != nil {
					return kerrors.NewForbidden(
						schema.GroupResource{Group: workercore.GroupName, Resource: "modeldeployments"},
						mdObj.Name,
						errors.New("forbidden"),
					)
				}
				return c.Update(ctx, obj, opts...)
			},
			SubResourceUpdate: func(ctx context.Context, c ctrlcli.Client, subResourceName string, obj ctrlcli.Object, opts ...ctrlcli.SubResourceUpdateOption) error {
				if _, ok := obj.(*workercore.ModelKernelArtifact); ok && subResourceName == "status" {
					mkaStatusUpdates++
					if failRestore && mkaStatusUpdates >= 2 {
						return errors.New("apiserver unavailable")
					}
				}
				return c.SubResource(subResourceName).Update(ctx, obj, opts...)
			},
		})
		rec := &ModelDeploymentForgerReconciler{Client: cli, APIReader: cli, Recorder: ctrlrecord.NewFakeRecorder(16), Now: func() time.Time { return curNow }}
		mdfReq := ctrl.Request{NamespacedName: ctrlcli.ObjectKeyFromObject(mdf)}

		// Pass 1: commit Forbidden + restore failure returns error without marking terminal Rejected.
		_, err := rec.Reconcile(context.Background(), mdfReq)
		require.Error(t, err, "restore failure must return an error so reconcile retries")
		assert.Contains(t, err.Error(), "apiserver unavailable")

		var gotMDF workercore.ModelDeploymentForger
		require.NoError(t, baseCli.Get(context.Background(), mdfReq.NamespacedName, &gotMDF))
		rs := findForgerRoleStatus(&gotMDF, "decode")
		require.NotNil(t, rs.LastPromoteRequest)
		assert.NotEqual(t, workercore.ModelDeploymentForgerPromoteRequestStateRejected, rs.LastPromoteRequest.State,
			"must not persist terminal Rejected when Soft quarantine restore failed")

		// Pass 2: once apiserver recovers, reconcilePromotingRole unwinds the Forbidden commit,
		// re-quarantines Soft, returns Phase to Idle, and persists terminal Rejected.
		failRestore = false
		_, err = rec.Reconcile(context.Background(), mdfReq)
		require.NoError(t, err)

		var gotMKA workercore.ModelKernelArtifact
		require.NoError(t, baseCli.Get(context.Background(), ctrlcli.ObjectKeyFromObject(mka), &gotMKA))
		assert.True(t, gotMKA.Status.Quarantined, "artifact must be re-quarantined when retry unwinds Forbidden commit")
		assert.Equal(t, workercore.ModelKernelArtifactQuarantineSeveritySoft, gotMKA.Status.QuarantineSeverity)

		require.NoError(t, baseCli.Get(context.Background(), mdfReq.NamespacedName, &gotMDF))
		rs = findForgerRoleStatus(&gotMDF, "decode")
		require.NotNil(t, rs.LastPromoteRequest)
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, rs.Phase)
		assert.Empty(t, rs.ActiveKernelArtifact)
		assert.Equal(t, workercore.ModelDeploymentForgerPromoteRequestStateRejected, rs.LastPromoteRequest.State)
		assert.Equal(t, "PromotionRejected", rs.LastPromoteRequest.Reason)
	})
}
