package modelforger

import (
	"path"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	kvalidation "k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"
	kueuectrlconst "sigs.k8s.io/kueue/pkg/controller/constants"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/modelkernelkey"
	"gpustack.ai/gpustack/pkg/nodefeature"
	"gpustack.ai/gpustack/pkg/utils/json"
)

func sampleForger() *workercore.ModelDeploymentForger {
	return &workercore.ModelDeploymentForger{
		ObjectMeta: meta.ObjectMeta{
			Name:      "qwen-decode-forger",
			Namespace: "team-a",
			UID:       types.UID("forger-uid-123"),
		},
	}
}

func sampleNodeHardware() modelkernelkey.NodeHardware {
	return modelkernelkey.NodeHardware{
		Key:          "nvidia-h100",
		Manufacturer: nodefeature.ManufacturerNVIDIA,
		Arch:         "sm_90a",
		SelectorLabels: map[string]string{
			"feature.node.kubernetes.io/gpustack-acceleratable-nvidia-h100":        "true",
			"feature.node.kubernetes.io/gpustack-acceleratable-nvidia-h100.comcap": "9.0a",
		},
	}
}

func assertRestrictedPSACompliant(t *testing.T, pod *core.Pod) {
	t.Helper()

	require.NotNil(t, pod.Spec.AutomountServiceAccountToken)
	require.False(t, *pod.Spec.AutomountServiceAccountToken)
	require.False(t, pod.Spec.HostNetwork)
	require.False(t, pod.Spec.HostPID)
	require.False(t, pod.Spec.HostIPC)
	require.Equal(t, core.RestartPolicyNever, pod.Spec.RestartPolicy)
	require.NotNil(t, pod.Spec.SecurityContext)
	require.Nil(t, pod.Spec.SecurityContext.RunAsNonRoot, "ForgeSandbox must not force RunAsNonRoot")
	require.Nil(t, pod.Spec.SecurityContext.RunAsUser, "ForgeSandbox must not force non-root UID")
	require.Nil(t, pod.Spec.SecurityContext.RunAsGroup, "ForgeSandbox must not force non-root GID")
	require.Nil(t, pod.Spec.SecurityContext.FSGroup, "ForgeSandbox must not force FSGroup")
	require.Empty(t, pod.Spec.SecurityContext.SupplementalGroups, "ForgeSandbox must not inject host SupplementalGroups")
	require.NotNil(t, pod.Spec.SecurityContext.SeccompProfile)
	require.Equal(t, core.SeccompProfileTypeRuntimeDefault, pod.Spec.SecurityContext.SeccompProfile.Type)

	hasTmpVol := false
	for _, vol := range pod.Spec.Volumes {
		require.Nil(t, vol.HostPath, "ForgeSandbox must never mount hostPath volume %q", vol.Name)
		require.Nil(t, vol.PersistentVolumeClaim, "ForgeSandbox must never mount PVC volume %q", vol.Name)
		if vol.Name == TmpVolumeName && vol.EmptyDir != nil && vol.EmptyDir.SizeLimit != nil {
			hasTmpVol = true
			require.True(t, defaultTmpSizeLimitQty.Equal(*vol.EmptyDir.SizeLimit))
		}
	}
	require.True(t, hasTmpVol, "ForgeSandbox must define bounded tmp emptyDir volume")

	allContainers := append([]core.Container{}, pod.Spec.InitContainers...)
	allContainers = append(allContainers, pod.Spec.Containers...)
	for _, c := range allContainers {
		require.NotNil(t, c.SecurityContext, "container %q missing SecurityContext", c.Name)
		require.NotNil(t, c.SecurityContext.Privileged)
		require.False(t, *c.SecurityContext.Privileged)
		require.NotNil(t, c.SecurityContext.AllowPrivilegeEscalation)
		require.False(t, *c.SecurityContext.AllowPrivilegeEscalation)
		require.NotNil(t, c.SecurityContext.ReadOnlyRootFilesystem)
		require.True(t, *c.SecurityContext.ReadOnlyRootFilesystem)
		require.Nil(t, c.SecurityContext.RunAsNonRoot)
		require.Nil(t, c.SecurityContext.RunAsUser)
		require.Nil(t, c.SecurityContext.RunAsGroup)
		require.NotNil(t, c.SecurityContext.Capabilities)
		require.Equal(t, []core.Capability{"ALL"}, c.SecurityContext.Capabilities.Drop)
		require.NotNil(t, c.SecurityContext.SeccompProfile)
		require.Equal(t, core.SeccompProfileTypeRuntimeDefault, c.SecurityContext.SeccompProfile.Type)

		switch c.Name {
		case RunnerContainerName:
			require.Contains(t, c.Ports, core.ContainerPort{
				Name:          ForgeSandboxMetricsPortName,
				ContainerPort: ForgeSandboxMetricsPort,
				Protocol:      core.ProtocolTCP,
			})
			require.Contains(t, c.VolumeMounts, core.VolumeMount{Name: TmpVolumeName, MountPath: TmpMountPath})
		case VerifierContainerName, HoldContainerName:
			require.Contains(t, c.VolumeMounts, core.VolumeMount{Name: TmpVolumeName, MountPath: TmpMountPath})
		}
	}
}

func TestBuildInputConfigMap_SuccessAndSizeLimit(t *testing.T) {
	t.Parallel()

	forger := sampleForger()
	validKey := sampleValidKernelKey(t, modelkernelkey.OpFamilyRMSNorm)
	hidden := int64(4096)
	def := Definition{
		Name:           "rmsnorm_hidden4096",
		OpType:         modelkernelkey.OpFamilyRMSNorm,
		LocalKernelKey: validKey,
		Axes: map[string]AxisSpec{
			"hidden_size": {Type: "const", Value: &hidden},
			"num_tokens":  {Type: "var"},
		},
		Inputs: map[string]TensorSpec{
			"x": {Shape: []string{"num_tokens", "hidden_size"}, Dtype: "bfloat16"},
		},
		Outputs: map[string]TensorSpec{
			"out": {Shape: []string{"num_tokens", "hidden_size"}, Dtype: "bfloat16"},
		},
		Reference: "def run(x): return x",
	}
	wl := Workload{
		UUID:               "wl-1",
		Definition:         def.Name,
		LocalKernelKey:     validKey,
		Axes:               map[string]int64{"num_tokens": 128},
		Inputs:             map[string]WorkloadInput{"x": {Type: "random"}},
		ObservedDurationUs: 88.5,
		CallCount:          4,
	}
	req := ForgeRequest{
		Engine:           "vLLM",
		EngineVersion:    "0.8.5",
		Manufacturer:     "nvidia",
		Architecture:     "sm_90a",
		TargetKernelKeys: []string{validKey},
		MinSpeedupRatio:  1.05,
		Atol:             1e-2,
		Rtol:             1e-2,
	}

	cm, items, err := BuildInputConfigMap(InputConfigMapSpec{
		Forger:      forger,
		Name:        "qwen-decode-forger-input-gen-1",
		RoleName:    "decode",
		Generation:  1,
		Request:     req,
		Definitions: []Definition{def},
		Workloads:   []Workload{wl},
	})
	require.NoError(t, err)
	require.Equal(t, "team-a", cm.Namespace)
	require.True(t, *cm.Immutable)
	require.Len(t, cm.OwnerReferences, 1)
	require.Equal(t, forger.UID, cm.OwnerReferences[0].UID)
	require.True(t, *cm.OwnerReferences[0].Controller)

	// Verify flat ConfigMap keys and nested KeyToPath projections.
	for k := range cm.Data {
		require.NotContains(t, k, "/")
	}
	require.Equal(t, ConfigMapVolumeItems(cm), items)

	paths := make(map[string]string, len(items))
	for _, it := range items {
		paths[it.Path] = it.Key
	}
	require.Contains(t, paths, ForgeRequestFileName)
	require.Contains(t, paths, "definitions/rmsnorm_hidden4096.json")
	require.Contains(t, paths, "workloads/rmsnorm_hidden4096.jsonl")

	// Reject ConfigMap exceeding 512 KiB.
	hugeDef := def
	hugeDef.Description = strings.Repeat("x", MaxInputConfigMapBytes)
	_, _, err = BuildInputConfigMap(InputConfigMapSpec{
		Forger:      forger,
		Name:        "too-big",
		RoleName:    "decode",
		Generation:  1,
		Request:     req,
		Definitions: []Definition{hugeDef},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "exceeds")
}

func TestBuildInputConfigMap_TrimsLowestDurationWorkloadsBeforeFailingSizeCap(t *testing.T) {
	t.Parallel()

	forger := sampleForger()
	rmsKey := sampleValidKernelKey(t, modelkernelkey.OpFamilyRMSNorm)
	lnKey := sampleValidKernelKey(t, modelkernelkey.OpFamilyLayerNorm)
	hidden := int64(4096)

	defA := Definition{
		Name:           "rmsnorm_hidden4096",
		OpType:         modelkernelkey.OpFamilyRMSNorm,
		LocalKernelKey: rmsKey,
		Axes: map[string]AxisSpec{
			"hidden_size": {Type: "const", Value: &hidden},
			"num_tokens":  {Type: "var"},
		},
		Inputs:    map[string]TensorSpec{"x": {Shape: []string{"num_tokens", "hidden_size"}, Dtype: "bfloat16"}},
		Outputs:   map[string]TensorSpec{"out": {Shape: []string{"num_tokens", "hidden_size"}, Dtype: "bfloat16"}},
		Reference: "def run(x): return x",
	}
	defB := Definition{
		Name:           "layernorm_hidden4096",
		OpType:         modelkernelkey.OpFamilyLayerNorm,
		LocalKernelKey: lnKey,
		Axes: map[string]AxisSpec{
			"hidden_size": {Type: "const", Value: &hidden},
			"num_tokens":  {Type: "var"},
		},
		Inputs:    map[string]TensorSpec{"x": {Shape: []string{"num_tokens", "hidden_size"}, Dtype: "bfloat16"}},
		Outputs:   map[string]TensorSpec{"out": {Shape: []string{"num_tokens", "hidden_size"}, Dtype: "bfloat16"}},
		Reference: "def run(x): return x",
	}
	req := ForgeRequest{
		Engine:           "vLLM",
		EngineVersion:    "0.8.5",
		Manufacturer:     "nvidia",
		Architecture:     "sm_90a",
		TargetKernelKeys: []string{rmsKey, lnKey},
		MinSpeedupRatio:  1.05,
		Atol:             1e-2,
		Rtol:             1e-2,
	}

	padding := strings.Repeat("p", 80<<10)
	durations := []float64{90.0, 20.0, 50.0, 50.0, 10.0, 80.0, 70.0}
	uuids := []string{"wl-b-90", "wl-b-20", "wl-b-50-a", "wl-b-50-b", "wl-b-10", "wl-b-80", "wl-b-70"}
	workloads := make([]Workload, 0, 1+len(durations))
	workloads = append(workloads, Workload{
		UUID:               "wl-defA-sole",
		Definition:         defA.Name,
		LocalKernelKey:     rmsKey,
		Axes:               map[string]int64{"num_tokens": 16},
		Inputs:             map[string]WorkloadInput{"x": {Type: "random", Value: padding}},
		ObservedDurationUs: 1.0, // lowest globally, but must be preserved as sole workload of defA
		CallCount:          1,
	})
	for i := range durations {
		workloads = append(workloads, Workload{
			UUID:               uuids[i],
			Definition:         defB.Name,
			LocalKernelKey:     lnKey,
			Axes:               map[string]int64{"num_tokens": int64(32 + i)},
			Inputs:             map[string]WorkloadInput{"x": {Type: "random", Value: padding}},
			ObservedDurationUs: durations[i],
			CallCount:          2,
		})
	}

	spec := InputConfigMapSpec{
		Forger:      forger,
		Name:        "near-cap-input",
		RoleName:    "decode",
		Generation:  1,
		Request:     req,
		Definitions: []Definition{defA, defB},
		Workloads:   workloads,
	}
	cm1, _, err := BuildInputConfigMap(spec)
	require.NoError(t, err)
	cm2, _, err := BuildInputConfigMap(spec)
	require.NoError(t, err)
	require.Equal(t, cm1.Data, cm2.Data, "workload trimming must be deterministic")

	totalBytes := 0
	for k, v := range cm1.Data {
		totalBytes += len(k) + len(v)
	}
	require.LessOrEqual(t, totalBytes, MaxInputConfigMapBytes)

	// defA's sole workload must be preserved despite having the lowest duration overall.
	require.Contains(t, cm1.Data["wl-rmsnorm_hidden4096.jsonl"], "wl-defA-sole")

	// defB must keep its top-duration workloads and drop the lowest-duration ones.
	defBJSONL := cm1.Data["wl-layernorm_hidden4096.jsonl"]
	require.Contains(t, defBJSONL, "wl-b-90")
	require.Contains(t, defBJSONL, "wl-b-80")
	require.Contains(t, defBJSONL, "wl-b-70")
	require.NotContains(t, defBJSONL, "wl-b-10")
	require.NotContains(t, defBJSONL, "wl-b-20")

	var encodedReq ForgeRequest
	require.NoError(t, json.Unmarshal([]byte(cm1.Data[ForgeRequestFileName]), &encodedReq))
	require.Positive(t, encodedReq.EvictedWorkloads, "forge-request.json must record evictedWorkloads count")

	// Irreducible single workload exceeding 512 KiB still fails with size-cap error.
	hugePadding := strings.Repeat("z", MaxInputConfigMapBytes)
	_, _, err = BuildInputConfigMap(InputConfigMapSpec{
		Forger:      forger,
		Name:        "irreducible-input",
		RoleName:    "decode",
		Generation:  1,
		Request:     req,
		Definitions: []Definition{defA},
		Workloads: []Workload{
			{
				UUID:               "wl-huge-sole",
				Definition:         defA.Name,
				LocalKernelKey:     rmsKey,
				Axes:               map[string]int64{"num_tokens": 16},
				Inputs:             map[string]WorkloadInput{"x": {Type: "random", Value: hugePadding}},
				ObservedDurationUs: 10.0,
			},
		},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "exceeds")
}

func TestBuildSandboxPod_MockAndExternalModes(t *testing.T) {
	t.Parallel()

	forger := sampleForger()
	hw := sampleNodeHardware()
	cpuQty := resource.MustParse("4")
	ramQty := resource.MustParse("16Gi")
	outLimit := resource.MustParse("4Gi")
	thresholds := VerificationThresholds{MinSpeedupRatio: 1.10, Atol: 1e-3, Rtol: 2e-3}
	accelRes := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeExclusive)

	t.Run("Mock mode builds restricted 1-GPU pipeline with operator helpers", func(t *testing.T) {
		t.Parallel()

		pod, err := BuildSandboxPod(SandboxPodSpec{
			Forger:             forger,
			Name:               "qwen-decode-forger-sb-1",
			RoleName:           "decode",
			Generation:         1,
			InputConfigMapName: "qwen-decode-forger-input-1",
			EntranceQueue:      "nvidia-h100-lq",
			Hardware:           hw,
			OperatorImage:      "gpustack/operator:v1.0.0",
			SandboxSpec: workercore.ModelDeploymentForgerSandboxSpec{
				RunnerMode:            workercore.ModelDeploymentForgerRunnerModeMock,
				PriorityClassName:     "forge-low",
				ActiveDeadlineSeconds: 900,
				OutputSizeLimit:       &outLimit,
				Resources: &workercore.ModelDeploymentForgerSandboxResources{
					CPU: &cpuQty,
					RAM: &ramQty,
				},
			},
			Thresholds:      &thresholds,
			HoldMaxDuration: 5 * time.Minute,
		})
		require.NoError(t, err)
		assertRestrictedPSACompliant(t, pod)

		require.Equal(t, "nvidia-h100-lq", pod.Labels[kueuectrlconst.QueueLabel])
		require.Equal(t, "forge-low", pod.Spec.PriorityClassName)
		require.Equal(t, int64(900), *pod.Spec.ActiveDeadlineSeconds)
		require.Equal(t, hw.SelectorLabels, pod.Spec.NodeSelector)
		require.Len(t, pod.Spec.InitContainers, 2)
		require.Equal(t, RunnerContainerName, pod.Spec.InitContainers[0].Name)
		require.Equal(t, []string{"model-forger", "mock", "--input-dir", InputMountPath, "--output-dir", OutputMountPath}, pod.Spec.InitContainers[0].Args)
		require.Equal(t, core.TerminationMessageFallbackToLogsOnError, pod.Spec.InitContainers[0].TerminationMessagePolicy)
		require.Equal(t, VerifierContainerName, pod.Spec.InitContainers[1].Name)
		require.Equal(t, []string{"model-forger", "verify"}, pod.Spec.InitContainers[1].Args[:2])
		require.Equal(t, core.TerminationMessageFallbackToLogsOnError, pod.Spec.InitContainers[1].TerminationMessagePolicy)
		require.Equal(t, []core.EnvVar{
			{Name: EnvForgeStateDir, Value: ""},
			{Name: EnvForgePreviousStateDir, Value: ""},
			{Name: EnvForgeEngineImage, Value: ""},
			{Name: EnvForgeKBDir, Value: ""},
			{Name: "HOME", Value: "/tmp"},
			{Name: "TMPDIR", Value: "/tmp"},
			{Name: "TRITON_CACHE_DIR", Value: "/tmp/triton"},
			{Name: "TORCHINDUCTOR_CACHE_DIR", Value: "/tmp/inductor"},
			{Name: "XDG_CACHE_HOME", Value: "/tmp/cache"},
		}, pod.Spec.InitContainers[0].Env)
		require.Len(t, pod.Spec.Containers, 1)
		require.Equal(t, HoldContainerName, pod.Spec.Containers[0].Name)
		require.Equal(t, []string{"model-forger", "hold", "--max-duration", "5m0s"}, pod.Spec.Containers[0].Args)

		// Exactly 1 whole accelerator card on runner and verifier, 0 on hold container.
		one := resource.MustParse("1")
		require.True(t, one.Equal(pod.Spec.InitContainers[0].Resources.Limits[accelRes]))
		require.True(t, one.Equal(pod.Spec.InitContainers[1].Resources.Limits[accelRes]))
		require.Empty(t, pod.Spec.Containers[0].Resources.Limits)

		// forge-verifier mounts forge-output read-only.
		var verifierOutMount *core.VolumeMount
		for i := range pod.Spec.InitContainers[1].VolumeMounts {
			vm := &pod.Spec.InitContainers[1].VolumeMounts[i]
			if vm.Name == OutputVolumeName {
				verifierOutMount = vm
			}
		}
		require.NotNil(t, verifierOutMount)
		require.True(t, verifierOutMount.ReadOnly)

		// Verify emptyDir size limits.
		volByName := make(map[string]core.Volume, len(pod.Spec.Volumes))
		for _, v := range pod.Spec.Volumes {
			volByName[v.Name] = v
		}
		require.True(t, outLimit.Equal(*volByName[OutputVolumeName].EmptyDir.SizeLimit))
		require.True(t, verifiedSizeLimitQty.Equal(*volByName[VerifiedVolumeName].EmptyDir.SizeLimit))
	})

	t.Run("External mode stages engine-sentinel via emptyDir without hostPath", func(t *testing.T) {
		t.Parallel()

		runnerSpec := &workercore.ModelDeploymentForgerSandboxRunner{
			Image:           "registry.local/forge-runner:v0.2.0",
			ImagePullPolicy: core.PullAlways,
			Command:         []string{"loopwright-forger"},
			Args:            []string{"--budget", "4"},
			Env: []workercore.ModelDeploymentForgerSandboxEnvVar{
				{Name: "LOOPWRIGHT_MODEL", Value: "gpt-5"},
				{
					Name: "LOOPWRIGHT_CONFIG_KEY",
					ValueFrom: &workercore.ModelDeploymentForgerSandboxEnvVarSource{
						ConfigMapKeyRef: &core.ConfigMapKeySelector{
							LocalObjectReference: core.LocalObjectReference{Name: "runner-cm"},
							Key:                  "endpoint",
						},
					},
				},
				{
					Name: "LOOPWRIGHT_TOKEN",
					ValueFrom: &workercore.ModelDeploymentForgerSandboxEnvVarSource{
						SecretKeyRef: &core.SecretKeySelector{
							LocalObjectReference: core.LocalObjectReference{Name: "runner-secret"},
							Key:                  "api-key",
						},
					},
				},
				{Name: "GPUSTACK_FORGE_INPUT_DIR", Value: "/evil/input"},
				{Name: "gpustack_forge_custom", Value: "filtered"},
			},
			EnvFrom: []core.EnvFromSource{
				{
					Prefix: "CFG_",
					ConfigMapRef: &core.ConfigMapEnvSource{
						LocalObjectReference: core.LocalObjectReference{Name: "runner-env-cm"},
					},
				},
				{
					SecretRef: &core.SecretEnvSource{
						LocalObjectReference: core.LocalObjectReference{Name: "runner-env-sec"},
					},
				},
			},
		}

		pod, err := BuildSandboxPod(SandboxPodSpec{
			Forger:             forger,
			Name:               "qwen-decode-forger-sb-ext-2",
			RoleName:           "decode",
			Generation:         2,
			InputConfigMapName: "qwen-decode-forger-input-2",
			EntranceQueue:      "nvidia-h100-lq",
			Hardware:           hw,
			OperatorImage:      "gpustack/operator:v1.0.0",
			EngineImage:        "vllm/vllm-openai:v0.8.5",
			ImagePullSecrets: []core.LocalObjectReference{
				{Name: "engine-regcred"},
				{Name: "shared-regcred"},
			},
			SandboxSpec: workercore.ModelDeploymentForgerSandboxSpec{
				RunnerMode: workercore.ModelDeploymentForgerRunnerModeExternal,
				Runner:     runnerSpec,
				ImagePullSecrets: []core.LocalObjectReference{
					{Name: "shared-regcred"},
					{Name: "runner-regcred"},
				},
			},
		})
		require.NoError(t, err)
		assertRestrictedPSACompliant(t, pod)

		require.Equal(t, DefaultSandboxTimeoutSeconds, *pod.Spec.ActiveDeadlineSeconds)
		require.Equal(t, []core.LocalObjectReference{
			{Name: "engine-regcred"},
			{Name: "shared-regcred"},
			{Name: "runner-regcred"},
		}, pod.Spec.ImagePullSecrets)

		require.Len(t, pod.Spec.InitContainers, 4)
		stagePluginCtr := pod.Spec.InitContainers[0]
		baselineCtr := pod.Spec.InitContainers[1]
		runnerCtr := pod.Spec.InitContainers[2]
		verifierCtr := pod.Spec.InitContainers[3]
		holdCtr := pod.Spec.Containers[0]
		require.Equal(t, StageEnginePluginContainerName, stagePluginCtr.Name)
		require.Equal(t, "registry.local/forge-runner:v0.2.0", stagePluginCtr.Image)
		require.Equal(t, core.PullAlways, stagePluginCtr.ImagePullPolicy)
		require.Empty(t, stagePluginCtr.Resources.Limits)
		require.Empty(t, stagePluginCtr.Resources.Requests)
		require.Equal(t, BaselineContainerName, baselineCtr.Name)
		require.Equal(t, "vllm/vllm-openai:v0.8.5", baselineCtr.Image)
		require.Equal(t, []string{"python3", "-m", "forgevo_verifier", "baseline"}, baselineCtr.Command)

		require.Equal(t, RunnerContainerName, runnerCtr.Name)
		require.Equal(t, "registry.local/forge-runner:v0.2.0", runnerCtr.Image)
		require.Equal(t, core.TerminationMessageFallbackToLogsOnError, runnerCtr.TerminationMessagePolicy)
		require.Equal(t, core.PullAlways, runnerCtr.ImagePullPolicy)
		require.Equal(t, []string{"loopwright-forger"}, runnerCtr.Command)
		require.Equal(t, []string{"--budget", "4"}, runnerCtr.Args)
		require.Len(t, runnerCtr.EnvFrom, 2)
		require.Equal(t, "runner-env-cm", runnerCtr.EnvFrom[0].ConfigMapRef.Name)
		require.Equal(t, "CFG_", runnerCtr.EnvFrom[0].Prefix)
		require.Equal(t, "runner-env-sec", runnerCtr.EnvFrom[1].SecretRef.Name)

		require.Equal(t, []core.EnvVar{
			{Name: envForgeInputDir, Value: InputMountPath},
			{Name: envForgeOutputDir, Value: OutputMountPath},
			{Name: envForgeStateDir, Value: ""},
			{Name: EnvForgePreviousStateDir, Value: ""},
			{Name: EnvForgeEngineImage, Value: "vllm/vllm-openai:v0.8.5"},
			{Name: EnvForgeKBDir, Value: ""},
			{Name: "HOME", Value: "/tmp"},
			{Name: "TMPDIR", Value: "/tmp"},
			{Name: "TRITON_CACHE_DIR", Value: "/tmp/triton"},
			{Name: "TORCHINDUCTOR_CACHE_DIR", Value: "/tmp/inductor"},
			{Name: "XDG_CACHE_HOME", Value: "/tmp/cache"},
			{Name: "LOOPWRIGHT_MODEL", Value: "gpt-5"},
			{
				Name: "LOOPWRIGHT_CONFIG_KEY",
				ValueFrom: &core.EnvVarSource{
					ConfigMapKeyRef: &core.ConfigMapKeySelector{
						LocalObjectReference: core.LocalObjectReference{Name: "runner-cm"},
						Key:                  "endpoint",
					},
				},
			},
			{
				Name: "LOOPWRIGHT_TOKEN",
				ValueFrom: &core.EnvVarSource{
					SecretKeyRef: &core.SecretKeySelector{
						LocalObjectReference: core.LocalObjectReference{Name: "runner-secret"},
						Key:                  "api-key",
					},
				},
			},
			{Name: EnvForgeBaselineFile, Value: path.Join(BaselineMountPath, BaselineFileName)},
		}, runnerCtr.Env)

		// Mutating input slices after BuildSandboxPod must not mutate rendered container fields.
		runnerSpec.Command[0] = "mutated"
		runnerSpec.Args[0] = "mutated"
		runnerSpec.EnvFrom[0].ConfigMapRef.Name = "mutated"
		require.Equal(t, "loopwright-forger", runnerCtr.Command[0])
		require.Equal(t, "--budget", runnerCtr.Args[0])
		require.Equal(t, "runner-env-cm", runnerCtr.EnvFrom[0].ConfigMapRef.Name)

		// Verifier and hold containers must never receive runner overrides.
		require.Equal(t, VerifierContainerName, verifierCtr.Name)
		require.Equal(t, "vllm/vllm-openai:v0.8.5", verifierCtr.Image)
		require.Equal(t, []string{"python3", "-m", "forgevo_verifier", "verify"}, verifierCtr.Command)
		require.Equal(t, core.TerminationMessageFallbackToLogsOnError, verifierCtr.TerminationMessagePolicy)
		require.NotContains(t, verifierCtr.Args, "--budget")
		require.Empty(t, verifierCtr.EnvFrom)
		require.Empty(t, verifierCtr.ImagePullPolicy)
		for _, ev := range verifierCtr.Env {
			require.NotContains(t, []string{"LOOPWRIGHT_MODEL", "LOOPWRIGHT_CONFIG_KEY", "LOOPWRIGHT_TOKEN"}, ev.Name)
		}

		require.Equal(t, HoldContainerName, holdCtr.Name)
		require.Empty(t, holdCtr.Env)
		require.Empty(t, holdCtr.EnvFrom)
		require.NotContains(t, holdCtr.Args, "--budget")
		require.Empty(t, holdCtr.ImagePullPolicy)

		// Default output emptyDir size limit is 2Gi.
		var outVol *core.Volume
		for i := range pod.Spec.Volumes {
			if pod.Spec.Volumes[i].Name == OutputVolumeName {
				outVol = &pod.Spec.Volumes[i]
			}
		}
		require.NotNil(t, outVol)
		require.True(t, defaultOutputSizeLimitQty.Equal(*outVol.EmptyDir.SizeLimit))
	})

	t.Run("Accelerator Exclusive, Sliced, Partitioned, and LocalStorage resources", func(t *testing.T) {
		t.Parallel()

		localStorageQty := resource.MustParse("20Gi")
		sliceableType := &workercore.InstanceType{
			ObjectMeta: meta.ObjectMeta{Name: "nvidia-h100-sliceable"},
			Status: workercore.InstanceTypeStatus{
				Detail: workercore.InstanceTypeDetail{
					Manufacturer: nodefeature.ManufacturerNVIDIA,
					InstanceTypeAcceleratorDetail: workercore.InstanceTypeAcceleratorDetail{
						SlicedDetail: workercore.AcceleratorSlicedDetail{
							Logical: workercore.AcceleratorSlicedLogicalDetail{Count: 4},
						},
					},
				},
			},
		}
		nonSliceableType := &workercore.InstanceType{
			ObjectMeta: meta.ObjectMeta{Name: "nvidia-h100-exclusive"},
			Status: workercore.InstanceTypeStatus{
				Detail: workercore.InstanceTypeDetail{
					Manufacturer: nodefeature.ManufacturerNVIDIA,
				},
			},
		}

		// Sliced mode + LocalStorage
		slicedPod, err := BuildSandboxPod(SandboxPodSpec{
			Forger:             forger,
			Name:               "sb-sliced",
			RoleName:           "decode",
			Generation:         1,
			InputConfigMapName: "cm-1",
			EntranceQueue:      "nvidia-h100-lq",
			AcceleratorType:    sliceableType,
			Hardware:           hw,
			OperatorImage:      "gpustack/operator:v1.0.0",
			SandboxSpec: workercore.ModelDeploymentForgerSandboxSpec{
				RunnerMode: workercore.ModelDeploymentForgerRunnerModeMock,
				Resources: &workercore.ModelDeploymentForgerSandboxResources{
					CPU:                               &cpuQty,
					RAM:                               &ramQty,
					LocalStorage:                      &localStorageQty,
					AcceleratorSlicedMemoryPercentage: 50,
					AcceleratorSlicedCoresPercentage:  25,
				},
			},
		})
		require.NoError(t, err)

		slicedCardRes := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModeSliced)
		slicedMemRes := nodefeature.GetAcceleratableSlicedMemoryPercentageResourceName(nodefeature.ManufacturerNVIDIA)
		slicedCoresRes := nodefeature.GetAcceleratableSlicedCoresPercentageResourceName(nodefeature.ManufacturerNVIDIA)
		one := resource.MustParse("1")
		fifty := resource.MustParse("50")
		twentyFive := resource.MustParse("25")

		for _, ctr := range slicedPod.Spec.InitContainers {
			require.True(t, one.Equal(ctr.Resources.Requests[slicedCardRes]))
			require.True(t, one.Equal(ctr.Resources.Limits[slicedCardRes]))
			require.True(t, fifty.Equal(ctr.Resources.Requests[slicedMemRes]))
			require.True(t, fifty.Equal(ctr.Resources.Limits[slicedMemRes]))
			require.True(t, twentyFive.Equal(ctr.Resources.Requests[slicedCoresRes]))
			require.True(t, twentyFive.Equal(ctr.Resources.Limits[slicedCoresRes]))
			require.True(t, localStorageQty.Equal(ctr.Resources.Requests[core.ResourceEphemeralStorage]))
			require.True(t, localStorageQty.Equal(ctr.Resources.Limits[core.ResourceEphemeralStorage]))
			require.NotContains(t, ctr.Resources.Requests, accelRes)
		}

		// Sliced mode rejected when AcceleratorType is not logically sliceable.
		_, err = BuildSandboxPod(SandboxPodSpec{
			Forger:             forger,
			Name:               "sb-sliced-bad",
			RoleName:           "decode",
			Generation:         1,
			InputConfigMapName: "cm-1",
			EntranceQueue:      "nvidia-h100-lq",
			AcceleratorType:    nonSliceableType,
			Hardware:           hw,
			OperatorImage:      "gpustack/operator:v1.0.0",
			SandboxSpec: workercore.ModelDeploymentForgerSandboxSpec{
				RunnerMode: workercore.ModelDeploymentForgerRunnerModeMock,
				Resources: &workercore.ModelDeploymentForgerSandboxResources{
					AcceleratorSlicedMemoryPercentage: 50,
				},
			},
		})
		require.Error(t, err)
		require.Contains(t, err.Error(), "logical slicing")

		// Partitioned mode renders .partitioned and .partitioned.<kind>-<profile> = 1.
		partPod, err := BuildSandboxPod(SandboxPodSpec{
			Forger:             forger,
			Name:               "sb-partitioned",
			RoleName:           "decode",
			Generation:         1,
			InputConfigMapName: "cm-1",
			EntranceQueue:      "nvidia-h100-lq",
			AcceleratorType:    nonSliceableType,
			Hardware:           hw,
			OperatorImage:      "gpustack/operator:v1.0.0",
			SandboxSpec: workercore.ModelDeploymentForgerSandboxSpec{
				RunnerMode: workercore.ModelDeploymentForgerRunnerModeMock,
				Resources: &workercore.ModelDeploymentForgerSandboxResources{
					AcceleratorPartitionedProfile: "3g.40gb",
				},
			},
		})
		require.NoError(t, err)

		partCardRes := nodefeature.GetAcceleratableResourceName(nodefeature.ManufacturerNVIDIA, workercore.DeviceAllocationModePartitioned)
		partProfRes := nodefeature.GetAcceleratablePartitionedProfileResourceName(nodefeature.ManufacturerNVIDIA, "3g.40gb")
		require.Equal(t, core.ResourceName("nvidia.com/gpu.partitioned.mig-3g.40gb"), partProfRes)
		for _, ctr := range partPod.Spec.InitContainers {
			require.True(t, one.Equal(ctr.Resources.Requests[partCardRes]))
			require.True(t, one.Equal(ctr.Resources.Limits[partCardRes]))
			require.True(t, one.Equal(ctr.Resources.Requests[partProfRes]))
			require.True(t, one.Equal(ctr.Resources.Limits[partProfRes]))
			require.NotContains(t, ctr.Resources.Requests, accelRes)
		}
	})

	t.Run("validation rejects missing required inputs", func(t *testing.T) {
		t.Parallel()

		badSpecs := []SandboxPodSpec{
			{},
			{Forger: &workercore.ModelDeploymentForger{}},
			{Forger: forger, Name: "", RoleName: "decode", Generation: 1, InputConfigMapName: "cm", EntranceQueue: "lq", OperatorImage: "op", Hardware: hw},
			{Forger: forger, Name: "sb", RoleName: "", Generation: 1, InputConfigMapName: "cm", EntranceQueue: "lq", OperatorImage: "op", Hardware: hw},
			{Forger: forger, Name: "sb", RoleName: "decode", Generation: 0, InputConfigMapName: "cm", EntranceQueue: "lq", OperatorImage: "op", Hardware: hw},
			{Forger: forger, Name: "sb", RoleName: "decode", Generation: 1, InputConfigMapName: "", EntranceQueue: "lq", OperatorImage: "op", Hardware: hw},
			{Forger: forger, Name: "sb", RoleName: "decode", Generation: 1, InputConfigMapName: "cm", EntranceQueue: "", OperatorImage: "op", Hardware: hw},
			{Forger: forger, Name: "sb", RoleName: "decode", Generation: 1, InputConfigMapName: "cm", EntranceQueue: "lq", OperatorImage: "", Hardware: hw},
			{
				Forger: forger, Name: "sb", RoleName: "decode", Generation: 1, InputConfigMapName: "cm", EntranceQueue: "lq", OperatorImage: "op", Hardware: hw,
				SandboxSpec: workercore.ModelDeploymentForgerSandboxSpec{RunnerMode: "Bogus"},
			},
			{
				Forger: forger, Name: "sb", RoleName: "decode", Generation: 1, InputConfigMapName: "cm", EntranceQueue: "lq", OperatorImage: "op", Hardware: hw,
				SandboxSpec: workercore.ModelDeploymentForgerSandboxSpec{RunnerMode: workercore.ModelDeploymentForgerRunnerModeExternal},
			},
			{
				Forger: forger, Name: "sb", RoleName: "decode", Generation: 1, InputConfigMapName: "cm", EntranceQueue: "lq", OperatorImage: "op", Hardware: hw,
				SandboxSpec: workercore.ModelDeploymentForgerSandboxSpec{
					RunnerMode: workercore.ModelDeploymentForgerRunnerModeExternal,
					Runner:     &workercore.ModelDeploymentForgerSandboxRunner{Image: "runner:v1"},
				},
			},
			{
				Forger: forger, Name: "sb", RoleName: "decode", Generation: 1, InputConfigMapName: "cm", EntranceQueue: "lq", OperatorImage: "op", Hardware: hw,
				SandboxSpec: workercore.ModelDeploymentForgerSandboxSpec{
					RunnerMode: workercore.ModelDeploymentForgerRunnerModeMock,
					Runner:     &workercore.ModelDeploymentForgerSandboxRunner{Image: "runner:v1"},
				},
			},
			{
				Forger: forger, Name: "sb", RoleName: "decode", Generation: 1, InputConfigMapName: "cm", EntranceQueue: "lq", OperatorImage: "op", Hardware: hw,
				SandboxSpec: workercore.ModelDeploymentForgerSandboxSpec{
					RunnerMode: workercore.ModelDeploymentForgerRunnerModeMock,
					Resources: &workercore.ModelDeploymentForgerSandboxResources{
						AcceleratorSlicedCoresPercentage: 50,
					},
				},
			},
			{
				Forger: forger, Name: "sb", RoleName: "decode", Generation: 1, InputConfigMapName: "cm", EntranceQueue: "lq", OperatorImage: "op", Hardware: hw,
				SandboxSpec: workercore.ModelDeploymentForgerSandboxSpec{
					RunnerMode: workercore.ModelDeploymentForgerRunnerModeMock,
					Resources: &workercore.ModelDeploymentForgerSandboxResources{
						AcceleratorPartitionedProfile:     "3g.40gb",
						AcceleratorSlicedMemoryPercentage: 50,
					},
				},
			},
			{
				Forger: forger, Name: "sb", RoleName: "decode", Generation: 1, InputConfigMapName: "cm", EntranceQueue: "lq", OperatorImage: "op",
				Manufacturer: nodefeature.ManufacturerAMD,
				Hardware: modelkernelkey.NodeHardware{
					Manufacturer:   nodefeature.ManufacturerAMD,
					SelectorLabels: map[string]string{"feature.node.kubernetes.io/gpustack-acceleratable-amd-mi300x": "true"},
				},
				SandboxSpec: workercore.ModelDeploymentForgerSandboxSpec{
					RunnerMode: workercore.ModelDeploymentForgerRunnerModeMock,
					Resources: &workercore.ModelDeploymentForgerSandboxResources{
						AcceleratorPartitionedProfile: "3g.40gb",
					},
				},
			},
			{
				Forger: forger, Name: "sb", RoleName: "decode", Generation: 1, InputConfigMapName: "cm", EntranceQueue: "lq", OperatorImage: "op",
				Manufacturer: "nvidia",
				SandboxSpec:  workercore.ModelDeploymentForgerSandboxSpec{RunnerMode: workercore.ModelDeploymentForgerRunnerModeMock},
			},
			{
				Forger: forger, Name: "sb", RoleName: "decode", Generation: 1, InputConfigMapName: "cm", EntranceQueue: "lq", OperatorImage: "op", Hardware: hw,
				Thresholds:  &VerificationThresholds{MinSpeedupRatio: 0.9},
				SandboxSpec: workercore.ModelDeploymentForgerSandboxSpec{RunnerMode: workercore.ModelDeploymentForgerRunnerModeMock},
			},
		}
		for _, spec := range badSpecs {
			_, err := BuildSandboxPod(spec)
			require.Error(t, err)
		}

		// ConfigMap builder validation edge cases.
		_, _, err := BuildInputConfigMap(InputConfigMapSpec{})
		require.Error(t, err)
		_, _, err = BuildInputConfigMap(InputConfigMapSpec{Forger: forger, Name: "", RoleName: "decode", Generation: 1})
		require.Error(t, err)
		_, _, err = BuildInputConfigMap(InputConfigMapSpec{Forger: forger, Name: "cm", RoleName: "decode", Generation: 0})
		require.Error(t, err)
		require.Nil(t, ConfigMapVolumeItems(nil))
		require.Equal(t, "op", sanitizeConfigMapSegment("///"))
		require.Len(t, sanitizeConfigMapSegment(strings.Repeat("a", 200)), 120)
	})
}

func TestBuildSandboxPod_StateOutput(t *testing.T) {
	t.Parallel()

	forger := sampleForger()
	hw := sampleNodeHardware()
	stateLimit := resource.MustParse("512Mi")

	externalSpec := func(stateOutput *workercore.ModelDeploymentForgerSandboxStateOutput) SandboxPodSpec {
		return SandboxPodSpec{
			Forger:             forger,
			Name:               "sb-state",
			RoleName:           "decode",
			Generation:         1,
			InputConfigMapName: "cm-1",
			EntranceQueue:      "nvidia-h100-lq",
			Hardware:           hw,
			OperatorImage:      "gpustack/operator:v1.0.0",
			EngineImage:        "vllm/vllm-openai:v0.8.5",
			SandboxSpec: workercore.ModelDeploymentForgerSandboxSpec{
				RunnerMode: workercore.ModelDeploymentForgerRunnerModeExternal,
				Runner: &workercore.ModelDeploymentForgerSandboxRunner{
					Image:   "registry.local/forge-runner:v0.2.0",
					Command: []string{"forge-runner"},
					Args:    []string{"forge", "--budget", "4"},
					Env:     []workercore.ModelDeploymentForgerSandboxEnvVar{{Name: "LOOPWRIGHT_MODEL", Value: "gpt-5"}},
				},
				StateOutput: stateOutput,
			},
		}
	}
	volumeByName := func(pod *core.Pod) map[string]core.Volume {
		vols := make(map[string]core.Volume, len(pod.Spec.Volumes))
		for i := range pod.Spec.Volumes {
			vols[pod.Spec.Volumes[i].Name] = pod.Spec.Volumes[i]
		}
		return vols
	}
	mountByName := func(c core.Container) map[string]core.VolumeMount {
		mounts := make(map[string]core.VolumeMount, len(c.VolumeMounts))
		for i := range c.VolumeMounts {
			mounts[c.VolumeMounts[i].Name] = c.VolumeMounts[i]
		}
		return mounts
	}
	envValues := func(c core.Container) map[string]string {
		vals := make(map[string]string, len(c.Env))
		for _, ev := range c.Env {
			vals[ev.Name] = ev.Value
		}
		return vals
	}

	t.Run("enabled state output adds state and step volumes, wraps External runner and verifier, and injects symmetric env", func(t *testing.T) {
		t.Parallel()

		pod, err := BuildSandboxPod(externalSpec(&workercore.ModelDeploymentForgerSandboxStateOutput{
			Enabled:   true,
			SizeLimit: &stateLimit,
		}))
		require.NoError(t, err)
		assertRestrictedPSACompliant(t, pod)

		vols := volumeByName(pod)
		stateVol, ok := vols[StateVolumeName]
		require.True(t, ok, "enabled stateOutput must add the %s volume", StateVolumeName)
		require.NotNil(t, stateVol.EmptyDir)
		require.Empty(t, stateVol.EmptyDir.Medium)
		require.True(t, stateLimit.Equal(*stateVol.EmptyDir.SizeLimit))

		stepVol, ok := vols[StepVolumeName]
		require.True(t, ok, "enabled stateOutput must add the %s volume", StepVolumeName)
		require.NotNil(t, stepVol.EmptyDir)
		require.True(t, stepSizeLimitQty.Equal(*stepVol.EmptyDir.SizeLimit))

		toolsVol, ok := vols[ToolsVolumeName]
		require.True(t, ok, "enabled stateOutput in External mode must add the %s volume", ToolsVolumeName)
		require.NotNil(t, toolsVol.EmptyDir)
		require.True(t, toolsSizeLimitQty.Equal(*toolsVol.EmptyDir.SizeLimit))

		require.Equal(t, StageToolsContainerName, pod.Spec.InitContainers[0].Name)
		stageCtr := initContainerByName(t, pod, StageToolsContainerName)
		runnerCtr := initContainerByName(t, pod, RunnerContainerName)
		verifierCtr := initContainerByName(t, pod, VerifierContainerName)
		require.Equal(t, RunnerContainerName, runnerCtr.Name)
		require.Empty(t, stageCtr.Args)
		require.Empty(t, stageCtr.TerminationMessagePolicy)
		stageToolsMount, ok := mountByName(stageCtr)[ToolsVolumeName]
		require.True(t, ok, "stage-tools must mount %s writable", ToolsVolumeName)
		require.Equal(t, ToolsMountPath, stageToolsMount.MountPath)
		require.False(t, stageToolsMount.ReadOnly)
		require.Equal(t, []string{
			"install", "-m", "0755", OperatorForgeStepSourcePath, path.Join(ToolsMountPath, ForgeStepBinaryName),
		}, stageCtr.Command)

		stateMount, ok := mountByName(runnerCtr)[StateVolumeName]
		require.True(t, ok, "runner must mount the state volume")
		require.Equal(t, StateMountPath, stateMount.MountPath)
		require.False(t, stateMount.ReadOnly)

		runnerStepMount, ok := mountByName(runnerCtr)[StepVolumeName]
		require.True(t, ok, "runner must mount the step volume")
		require.Equal(t, StepMountPath, runnerStepMount.MountPath)
		require.False(t, runnerStepMount.ReadOnly)

		runnerToolsMount, ok := mountByName(runnerCtr)[ToolsVolumeName]
		require.True(t, ok, "runner must mount %s read-only", ToolsVolumeName)
		require.Equal(t, ToolsMountPath, runnerToolsMount.MountPath)
		require.True(t, runnerToolsMount.ReadOnly)

		forgeStepPath := path.Join(ToolsMountPath, ForgeStepBinaryName)
		require.Equal(t, []string{
			forgeStepPath,
			"--role", StepRoleRunner,
			"--step-dir", StepMountPath,
			"--",
		}, runnerCtr.Command)
		require.Equal(t, []string{"forge-runner", "forge", "--budget", "4"}, runnerCtr.Args)

		verifierStepMount, ok := mountByName(verifierCtr)[StepVolumeName]
		require.True(t, ok, "verifier must mount the step volume")
		require.Equal(t, StepMountPath, verifierStepMount.MountPath)
		require.True(t, verifierStepMount.ReadOnly)

		verifierToolsMount, ok := mountByName(verifierCtr)[ToolsVolumeName]
		require.True(t, ok, "verifier must mount %s read-only", ToolsVolumeName)
		require.Equal(t, ToolsMountPath, verifierToolsMount.MountPath)
		require.True(t, verifierToolsMount.ReadOnly)

		require.Equal(t, []string{
			forgeStepPath,
			"--role", StepRoleVerifier,
			"--step-dir", StepMountPath,
			"--skip-if-runner-failed",
			"--skip-if-missing", path.Join(OutputMountPath, DispatchManifestFileName),
			"--",
		}, verifierCtr.Command)
		require.Equal(t, []string{
			"python3", "-m", "forgevo_verifier", "verify",
		}, verifierCtr.Args[:4])
		require.Equal(t, core.TerminationMessageFallbackToLogsOnError, verifierCtr.TerminationMessagePolicy)

		// Verifier, stage-tools, baseline, and hold never mount state; baseline, stage-engine-plugin, and hold never mount tools; stage and hold never mount step.
		for _, ctr := range pod.Spec.InitContainers {
			if ctr.Name != RunnerContainerName {
				require.NotContains(t, mountByName(ctr), StateVolumeName)
			}
			if ctr.Name != StageToolsContainerName && ctr.Name != RunnerContainerName && ctr.Name != VerifierContainerName {
				require.NotContains(t, mountByName(ctr), ToolsVolumeName)
			}
		}
		require.NotContains(t, mountByName(stageCtr), StepVolumeName)
		for _, ctr := range pod.Spec.Containers {
			require.NotContains(t, mountByName(ctr), StateVolumeName)
			require.NotContains(t, mountByName(ctr), StepVolumeName)
			require.NotContains(t, mountByName(ctr), ToolsVolumeName)
		}

		// The operator-injected variables stay ahead of the user env and include GPUSTACK_FORGE_PREVIOUS_STATE_DIR="".
		require.Equal(t, []core.EnvVar{
			{Name: envForgeInputDir, Value: InputMountPath},
			{Name: envForgeOutputDir, Value: OutputMountPath},
			{Name: envForgeStateDir, Value: StateMountPath},
			{Name: EnvForgePreviousStateDir, Value: ""},
			{Name: EnvForgeEngineImage, Value: "vllm/vllm-openai:v0.8.5"},
			{Name: EnvForgeKBDir, Value: ""},
			{Name: "HOME", Value: "/tmp"},
			{Name: "TMPDIR", Value: "/tmp"},
			{Name: "TRITON_CACHE_DIR", Value: "/tmp/triton"},
			{Name: "TORCHINDUCTOR_CACHE_DIR", Value: "/tmp/inductor"},
			{Name: "XDG_CACHE_HOME", Value: "/tmp/cache"},
			{Name: "LOOPWRIGHT_MODEL", Value: "gpt-5"},
			{Name: EnvForgeBaselineFile, Value: path.Join(BaselineMountPath, BaselineFileName)},
		}, runnerCtr.Env)
	})

	t.Run("enabled state output with EnableEnginePlugin=false orders forge-stage-tools first and isolates forge-tools", func(t *testing.T) {
		t.Parallel()

		spec := externalSpec(&workercore.ModelDeploymentForgerSandboxStateOutput{
			Enabled:   true,
			SizeLimit: &stateLimit,
		})
		spec.EnableEnginePlugin = ptr.To(false)
		pod, err := BuildSandboxPod(spec)
		require.NoError(t, err)
		assertRestrictedPSACompliant(t, pod)

		require.Len(t, pod.Spec.InitContainers, 3)
		require.Equal(t, StageToolsContainerName, pod.Spec.InitContainers[0].Name)
		require.Equal(t, RunnerContainerName, pod.Spec.InitContainers[1].Name)
		require.Equal(t, VerifierContainerName, pod.Spec.InitContainers[2].Name)
		stageTools, ok := mountByName(pod.Spec.InitContainers[0])[ToolsVolumeName]
		require.True(t, ok, "stage-tools must mount %s", ToolsVolumeName)
		require.False(t, stageTools.ReadOnly)
		runnerTools, ok := mountByName(pod.Spec.InitContainers[1])[ToolsVolumeName]
		require.True(t, ok, "runner must mount %s", ToolsVolumeName)
		require.True(t, runnerTools.ReadOnly)
		verifierTools, ok := mountByName(pod.Spec.InitContainers[2])[ToolsVolumeName]
		require.True(t, ok, "verifier must mount %s", ToolsVolumeName)
		require.True(t, verifierTools.ReadOnly)
		// With EnableEnginePlugin=false, forge-verifier must NOT pass --skip-if-runner-failed or
		// --skip-if-missing so ENGINE_PLUGIN_REQUIRED is always surfaced in the termination log.
		require.NotContains(t, pod.Spec.InitContainers[2].Command, "--skip-if-runner-failed")
		require.NotContains(t, pod.Spec.InitContainers[2].Command, "--skip-if-missing")
		require.Contains(t, strings.Join(pod.Spec.InitContainers[2].Args, " "), "ENGINE_PLUGIN_REQUIRED")
	})

	t.Run("enabled state output wraps Mock mode runner and verifier with built-in gpustack-forge-step", func(t *testing.T) {
		t.Parallel()

		pod, err := BuildSandboxPod(SandboxPodSpec{
			Forger:             forger,
			Name:               "sb-state-mock",
			RoleName:           "decode",
			Generation:         1,
			InputConfigMapName: "cm-1",
			EntranceQueue:      "nvidia-h100-lq",
			Hardware:           hw,
			OperatorImage:      "gpustack/operator:v1.0.0",
			SandboxSpec: workercore.ModelDeploymentForgerSandboxSpec{
				RunnerMode:  workercore.ModelDeploymentForgerRunnerModeMock,
				StateOutput: &workercore.ModelDeploymentForgerSandboxStateOutput{Enabled: true},
			},
		})
		require.NoError(t, err)
		assertRestrictedPSACompliant(t, pod)

		require.Contains(t, volumeByName(pod), StateVolumeName)
		require.Contains(t, volumeByName(pod), StepVolumeName)
		require.NotContains(t, volumeByName(pod), ToolsVolumeName)
		runnerCtr := pod.Spec.InitContainers[0]
		verifierCtr := pod.Spec.InitContainers[1]
		stateMount, ok := mountByName(runnerCtr)[StateVolumeName]
		require.True(t, ok, "runner must mount the state volume")
		require.Equal(t, StateMountPath, stateMount.MountPath)
		require.False(t, stateMount.ReadOnly)
		require.False(t, mountByName(runnerCtr)[StepVolumeName].ReadOnly)
		require.True(t, mountByName(verifierCtr)[StepVolumeName].ReadOnly)
		require.Equal(t, StateMountPath, envValues(runnerCtr)[envForgeStateDir])
		require.Empty(t, envValues(runnerCtr)[EnvForgePreviousStateDir])
		require.Contains(t, envValues(runnerCtr), EnvForgePreviousStateDir)
		require.NotContains(t, mountByName(verifierCtr), StateVolumeName)

		require.Equal(t, []string{
			OperatorForgeStepSourcePath,
			"--role", StepRoleRunner,
			"--step-dir", StepMountPath,
			"--",
		}, runnerCtr.Command)
		require.Equal(t, []string{
			"gpustack-operator", "model-forger", "mock",
			"--input-dir", InputMountPath,
			"--output-dir", OutputMountPath,
		}, runnerCtr.Args)

		require.Equal(t, []string{
			OperatorForgeStepSourcePath,
			"--role", StepRoleVerifier,
			"--step-dir", StepMountPath,
			"--skip-if-runner-failed",
			"--skip-if-missing", path.Join(OutputMountPath, DispatchManifestFileName),
			"--",
		}, verifierCtr.Command)
		require.Equal(t, []string{
			"gpustack-operator", "model-forger", "verify",
		}, verifierCtr.Args[:3])
		require.Equal(t, core.TerminationMessageFallbackToLogsOnError, verifierCtr.TerminationMessagePolicy)
	})

	t.Run("enabled state output with missing or zero sizeLimit defaults to 256Mi", func(t *testing.T) {
		t.Parallel()

		zeroQty := resource.MustParse("0")
		for name, sizeLimit := range map[string]*resource.Quantity{
			"missing": nil,
			"zero":    &zeroQty,
		} {
			t.Run(name, func(t *testing.T) {
				t.Parallel()

				pod, err := BuildSandboxPod(externalSpec(&workercore.ModelDeploymentForgerSandboxStateOutput{
					Enabled:   true,
					SizeLimit: sizeLimit,
				}))
				require.NoError(t, err)
				stateVol, ok := volumeByName(pod)[StateVolumeName]
				require.True(t, ok, "enabled stateOutput must add the %s volume", StateVolumeName)
				require.True(t, defaultStateOutputSizeLimitQty.Equal(*stateVol.EmptyDir.SizeLimit))
			})
		}
	})

	t.Run("disabled state output leaves containers unwrapped, adds no state or step volume, and injects empty state vars", func(t *testing.T) {
		t.Parallel()

		pod, err := BuildSandboxPod(externalSpec(&workercore.ModelDeploymentForgerSandboxStateOutput{
			Enabled:   false,
			SizeLimit: &stateLimit,
		}))
		require.NoError(t, err)
		assertRestrictedPSACompliant(t, pod)

		require.NotContains(t, volumeByName(pod), StateVolumeName)
		require.NotContains(t, volumeByName(pod), StepVolumeName)
		require.NotContains(t, volumeByName(pod), ToolsVolumeName)
		runnerCtr := initContainerByName(t, pod, RunnerContainerName)
		verifierCtr := initContainerByName(t, pod, VerifierContainerName)
		require.NotContains(t, mountByName(runnerCtr), StateVolumeName)
		require.NotContains(t, mountByName(runnerCtr), StepVolumeName)
		require.NotContains(t, mountByName(runnerCtr), ToolsVolumeName)
		require.NotContains(t, mountByName(verifierCtr), StepVolumeName)
		require.NotContains(t, mountByName(verifierCtr), ToolsVolumeName)
		require.Equal(t, []string{"forge-runner"}, runnerCtr.Command)
		require.Equal(t, []string{"forge", "--budget", "4"}, runnerCtr.Args)
		require.Equal(t, []string{"python3", "-m", "forgevo_verifier", "verify"}, verifierCtr.Command)
		vals := envValues(runnerCtr)
		require.Contains(t, vals, envForgeStateDir)
		require.Empty(t, vals[envForgeStateDir])
		require.Contains(t, vals, EnvForgePreviousStateDir)
		require.Empty(t, vals[EnvForgePreviousStateDir])
	})

	t.Run("absent state output leaves containers unwrapped, adds no volume, and still injects empty state vars to shadow envFrom", func(t *testing.T) {
		t.Parallel()

		spec := externalSpec(nil)
		spec.SandboxSpec.Runner.EnvFrom = []core.EnvFromSource{{
			ConfigMapRef: &core.ConfigMapEnvSource{
				LocalObjectReference: core.LocalObjectReference{Name: "runner-env-cm"},
			},
		}}
		pod, err := BuildSandboxPod(spec)
		require.NoError(t, err)
		assertRestrictedPSACompliant(t, pod)

		require.NotContains(t, volumeByName(pod), StateVolumeName)
		require.NotContains(t, volumeByName(pod), StepVolumeName)
		require.NotContains(t, volumeByName(pod), ToolsVolumeName)
		runnerCtr := initContainerByName(t, pod, RunnerContainerName)
		verifierCtr := initContainerByName(t, pod, VerifierContainerName)
		require.NotContains(t, mountByName(runnerCtr), StateVolumeName)
		require.NotContains(t, mountByName(runnerCtr), StepVolumeName)
		require.NotContains(t, mountByName(runnerCtr), ToolsVolumeName)
		require.Equal(t, []string{"forge-runner"}, runnerCtr.Command)
		require.Equal(t, []string{"python3", "-m", "forgevo_verifier", "verify"}, verifierCtr.Command)
		vals := envValues(runnerCtr)
		require.Contains(t, vals, envForgeStateDir)
		require.Empty(t, vals[envForgeStateDir])
		require.Contains(t, vals, EnvForgePreviousStateDir)
		require.Empty(t, vals[EnvForgePreviousStateDir])
	})

	t.Run("explicit state variable shadows an envFrom key of the same name", func(t *testing.T) {
		t.Parallel()

		spec := externalSpec(&workercore.ModelDeploymentForgerSandboxStateOutput{Enabled: true})
		spec.SandboxSpec.Runner = &workercore.ModelDeploymentForgerSandboxRunner{
			Image: "registry.local/forge-runner:v0.2.0",
			EnvFrom: []core.EnvFromSource{{
				ConfigMapRef: &core.ConfigMapEnvSource{
					LocalObjectReference: core.LocalObjectReference{Name: "runner-env-cm"},
				},
			}},
		}
		pod, err := BuildSandboxPod(spec)
		require.NoError(t, err)

		runnerCtr := initContainerByName(t, pod, RunnerContainerName)
		// envFrom applies before env, so the explicit injected variable wins over any
		// GPUSTACK_FORGE_STATE_DIR or GPUSTACK_FORGE_PREVIOUS_STATE_DIR key the source carries.
		require.Len(t, runnerCtr.EnvFrom, 1)
		require.Equal(t, "runner-env-cm", runnerCtr.EnvFrom[0].ConfigMapRef.Name)
		require.Equal(t, StateMountPath, envValues(runnerCtr)[envForgeStateDir])
		require.Empty(t, envValues(runnerCtr)[EnvForgePreviousStateDir])
	})
}

func TestParseStepTermination(t *testing.T) {
	t.Parallel()

	t.Run("ParseStepTermination and LastNonEmptyLine table cases", func(t *testing.T) {
		t.Parallel()

		cases := []struct {
			name  string
			state *core.ContainerStateTerminated
			want  StepTermination
		}{
			{
				name:  "nil terminated state",
				state: nil,
				want:  StepTermination{},
			},
			{
				name:  "unwrapped exit 0",
				state: &core.ContainerStateTerminated{ExitCode: 0},
				want:  StepTermination{ExitCode: 0},
			},
			{
				name: "unwrapped FallbackToLogsOnError Python traceback extracts final exception line",
				state: &core.ContainerStateTerminated{
					ExitCode: 1,
					Message:  "Traceback (most recent call last):\r\n  File \"runner.py\", line 42\r\nRuntimeError: CUDA out of memory\r\n\r\n",
				},
				want: StepTermination{
					ExitCode: 1,
					Message:  "RuntimeError: CUDA out of memory",
				},
			},
			{
				name: "wrapped exit 0",
				state: &core.ContainerStateTerminated{
					ExitCode: 0,
					Message:  "gpustack-step-v1:0\n",
				},
				want: StepTermination{ExitCode: 0},
			},
			{
				name: "wrapped exit 1 with multi-line message extracts last non-empty line",
				state: &core.ContainerStateTerminated{
					ExitCode: 0,
					Message:  "gpustack-step-v1:1\nsearched 12 candidates\nno kernel beat baseline\n\n",
				},
				want: StepTermination{
					ExitCode: 1,
					Message:  "no kernel beat baseline",
				},
			},
			{
				name: "wrapped skipped verifier",
				state: &core.ContainerStateTerminated{
					ExitCode: 0,
					Message:  "gpustack-step-v1:skipped\n",
				},
				want: StepTermination{
					ExitCode: 0,
					Skipped:  true,
				},
			},
			{
				name: "non-zero container exit code overrides spoofed gpustack-step-v1:0 header",
				state: &core.ContainerStateTerminated{
					ExitCode: 137,
					Message:  "gpustack-step-v1:0\nOOMKilled",
				},
				want: StepTermination{
					ExitCode: 137,
					Message:  "OOMKilled",
				},
			},
			{
				name: "non-zero container exit code overrides gpustack-step-v1:skipped header",
				state: &core.ContainerStateTerminated{
					ExitCode: 137,
					Message:  "gpustack-step-v1:skipped\nkilled",
				},
				want: StepTermination{
					ExitCode: 137,
					Skipped:  false,
					Message:  "killed",
				},
			},
			{
				name: "malformed gpustack-step-v1 header fails closed to exit 1",
				state: &core.ContainerStateTerminated{
					ExitCode: 0,
					Message:  "gpustack-step-v1:not-a-number\nbad payload",
				},
				want: StepTermination{
					ExitCode: 1,
					Message:  "bad payload",
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				require.Equal(t, tc.want, ParseStepTermination(tc.state))
			})
		}

		// Verify 4096-byte cap on FormatStepTermination for multi-line and single-line inputs.
		longMulti := strings.Repeat("trace line "+strings.Repeat("x", 100)+"\n", 60) + "AssertionError: final diagnostic\n"
		formattedMulti := FormatStepTermination(1, longMulti)
		require.LessOrEqual(t, len(formattedMulti), MaxStepTerminationBytes)
		require.Equal(t, StepTermination{
			ExitCode: 1,
			Message:  "AssertionError: final diagnostic",
		}, ParseStepTermination(&core.ContainerStateTerminated{ExitCode: 0, Message: formattedMulti}))

		longSingle := "RuntimeError: " + strings.Repeat("é", 3000)
		formattedSingle := FormatStepTermination(2, longSingle)
		require.LessOrEqual(t, len(formattedSingle), MaxStepTerminationBytes)
		parsedSingle := ParseStepTermination(&core.ContainerStateTerminated{ExitCode: 0, Message: formattedSingle})
		require.Equal(t, int32(2), parsedSingle.ExitCode)
		require.True(t, strings.HasPrefix(parsedSingle.Message, "RuntimeError: é"))
	})
}

func TestSandboxLabels_DefensivelyTruncateLongForgerAndRoleNames(t *testing.T) {
	t.Parallel()

	longForgerName := strings.Repeat("forger-name-segment-", 5) // 100 chars
	longRoleName := strings.Repeat("decode-role-segment-", 5)   // 100 chars
	forger := &workercore.ModelDeploymentForger{
		ObjectMeta: meta.ObjectMeta{
			Name:      longForgerName,
			Namespace: "team-a",
			UID:       types.UID("forger-uid-long"),
		},
	}
	validKey := sampleValidKernelKey(t, modelkernelkey.OpFamilyRMSNorm)
	req := ForgeRequest{
		Engine:           "vLLM",
		EngineVersion:    "0.8.5",
		Manufacturer:     "nvidia",
		Architecture:     "sm_90a",
		TargetKernelKeys: []string{validKey},
		MinSpeedupRatio:  1.05,
		Atol:             1e-2,
		Rtol:             1e-2,
	}

	cm, _, err := BuildInputConfigMap(InputConfigMapSpec{
		Forger:     forger,
		Name:       "long-forger-input-1",
		RoleName:   longRoleName,
		Generation: 1,
		Request:    req,
	})
	require.NoError(t, err)
	for k, v := range cm.Labels {
		require.LessOrEqual(t, len(v), kvalidation.DNS1123LabelMaxLength, "ConfigMap label %s=%q exceeds 63 chars", k, v)
		require.Empty(t, kvalidation.IsValidLabelValue(v), "ConfigMap label %s=%q is not a valid K8s label value", k, v)
	}

	pod, err := BuildSandboxPod(SandboxPodSpec{
		Forger:             forger,
		Name:               "long-forger-sb-1",
		RoleName:           longRoleName,
		Generation:         1,
		InputConfigMapName: "long-forger-input-1",
		EntranceQueue:      "nvidia-h100-lq",
		Hardware:           sampleNodeHardware(),
		OperatorImage:      "gpustack/operator:v1.0.0",
		SandboxSpec: workercore.ModelDeploymentForgerSandboxSpec{
			RunnerMode: workercore.ModelDeploymentForgerRunnerModeMock,
		},
	})
	require.NoError(t, err)
	for k, v := range pod.Labels {
		require.LessOrEqual(t, len(v), kvalidation.DNS1123LabelMaxLength, "Pod label %s=%q exceeds 63 chars", k, v)
		require.Empty(t, kvalidation.IsValidLabelValue(v), "Pod label %s=%q is not a valid K8s label value", k, v)
	}
	require.Equal(t, cm.Labels[SandboxLabelInstance], pod.Labels[SandboxLabelInstance])
	require.Equal(t, cm.Labels[SandboxLabelRole], pod.Labels[SandboxLabelRole])
}

func TestBuildSandboxPod_KnowledgePacksAndEngineImageEnv(t *testing.T) {
	t.Parallel()

	forger := sampleForger()
	hw := sampleNodeHardware()
	digest := "sha256:" + strings.Repeat("a", 64)
	engineImg := "vllm/vllm-openai@" + digest

	pod, err := BuildSandboxPod(SandboxPodSpec{
		Forger:             forger,
		Name:               "sb-kb",
		RoleName:           "decode",
		Generation:         1,
		InputConfigMapName: "cm-1",
		EntranceQueue:      "nvidia-h100-lq",
		Hardware:           hw,
		OperatorImage:      "gpustack/operator:v1.0.0",
		EngineImage:        engineImg,
		SandboxSpec: workercore.ModelDeploymentForgerSandboxSpec{
			RunnerMode: workercore.ModelDeploymentForgerRunnerModeExternal,
			Runner: &workercore.ModelDeploymentForgerSandboxRunner{
				Image: "registry.local/forge-runner:v0.2.0",
			},
			KnowledgePacks: []workercore.ModelDeploymentForgerKnowledgePack{
				{
					Name: "hopper-hub",
					Source: workercore.ModelDeploymentForgerKnowledgePackSource{
						ArtifactRef: &workercore.ModelDeploymentForgerKnowledgePackArtifactRef{Name: "hopper-art"},
					},
				},
				{
					Name: "model-oci",
					Source: workercore.ModelDeploymentForgerKnowledgePackSource{
						Image: &workercore.ModelArtifactImageSource{Reference: "registry.local/kb/model@" + digest},
					},
				},
			},
		},
		KnowledgePackMounts: []SandboxKnowledgePackMount{
			{
				Name: "hopper-hub",
				VolumeSource: core.VolumeSource{
					CSI: &core.CSIVolumeSource{
						Driver: "model.csi.gpustack.ai",
						VolumeAttributes: map[string]string{
							"artifact":       "hopper-art",
							"artifactUID":    "art-uid-1",
							"manifestDigest": digest,
						},
					},
				},
			},
			{
				Name: "model-oci",
				VolumeSource: core.VolumeSource{
					Image: &core.ImageVolumeSource{
						Reference: "registry.local/kb/model@" + digest,
					},
				},
			},
		},
	})
	require.NoError(t, err)
	assertRestrictedPSACompliant(t, pod)

	runnerCtr := initContainerByName(t, pod, RunnerContainerName)
	envMap := make(map[string]string, len(runnerCtr.Env))
	for _, ev := range runnerCtr.Env {
		envMap[ev.Name] = ev.Value
	}
	require.Equal(t, engineImg, envMap[EnvForgeEngineImage])
	require.Equal(t, KBMountBasePath, envMap[EnvForgeKBDir])

	runnerMounts := make(map[string]core.VolumeMount, len(runnerCtr.VolumeMounts))
	for _, vm := range runnerCtr.VolumeMounts {
		runnerMounts[vm.MountPath] = vm
	}
	require.True(t, runnerMounts["/var/run/gpustack/forge/kb/hopper-hub"].ReadOnly)
	require.True(t, runnerMounts["/var/run/gpustack/forge/kb/model-oci"].ReadOnly)

	// Verifier, stage-sentinel, baseline, and hold containers must never mount knowledgePacks.
	for _, ctr := range append(slices.Clone(pod.Spec.InitContainers), pod.Spec.Containers...) {
		if ctr.Name == RunnerContainerName {
			continue
		}
		for _, vm := range ctr.VolumeMounts {
			require.False(t, strings.HasPrefix(vm.MountPath, KBMountBasePath),
				"container %q must not mount knowledge pack %q", ctr.Name, vm.MountPath)
		}
	}

	// PVC and hostPath knowledgePack mounts are rejected fail-closed.
	_, err = BuildSandboxPod(SandboxPodSpec{
		Forger:             forger,
		Name:               "sb-kb-pvc",
		RoleName:           "decode",
		Generation:         1,
		InputConfigMapName: "cm-1",
		EntranceQueue:      "nvidia-h100-lq",
		Hardware:           hw,
		OperatorImage:      "gpustack/operator:v1.0.0",
		SandboxSpec: workercore.ModelDeploymentForgerSandboxSpec{
			RunnerMode: workercore.ModelDeploymentForgerRunnerModeMock,
		},
		KnowledgePackMounts: []SandboxKnowledgePackMount{
			{
				Name: "bad-pvc",
				VolumeSource: core.VolumeSource{
					PersistentVolumeClaim: &core.PersistentVolumeClaimVolumeSource{ClaimName: "pvc-1"},
				},
			},
		},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "PersistentVolumeClaim")

	// Pack names longer than MaxKnowledgePackNameLen (54) and unpinned fallback images fail closed.
	_, err = BuildSandboxPod(SandboxPodSpec{
		Forger:             forger,
		Name:               "sb-kb-too-long",
		RoleName:           "decode",
		Generation:         1,
		InputConfigMapName: "cm-1",
		EntranceQueue:      "nvidia-h100-lq",
		Hardware:           hw,
		OperatorImage:      "gpustack/operator:v1.0.0",
		SandboxSpec: workercore.ModelDeploymentForgerSandboxSpec{
			RunnerMode: workercore.ModelDeploymentForgerRunnerModeMock,
			KnowledgePacks: []workercore.ModelDeploymentForgerKnowledgePack{{
				Name: strings.Repeat("k", MaxKnowledgePackNameLen+1),
				Source: workercore.ModelDeploymentForgerKnowledgePackSource{
					Image: &workercore.ModelArtifactImageSource{Reference: "registry.local/kb/model@" + digest},
				},
			}},
		},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "exceeds")

	_, err = BuildSandboxPod(SandboxPodSpec{
		Forger:             forger,
		Name:               "sb-kb-unpinned",
		RoleName:           "decode",
		Generation:         1,
		InputConfigMapName: "cm-1",
		EntranceQueue:      "nvidia-h100-lq",
		Hardware:           hw,
		OperatorImage:      "gpustack/operator:v1.0.0",
		SandboxSpec: workercore.ModelDeploymentForgerSandboxSpec{
			RunnerMode: workercore.ModelDeploymentForgerRunnerModeMock,
			KnowledgePacks: []workercore.ModelDeploymentForgerKnowledgePack{{
				Name: "unpinned-oci",
				Source: workercore.ModelDeploymentForgerKnowledgePackSource{
					Image: &workercore.ModelArtifactImageSource{Reference: "registry.local/kb/model:latest"},
				},
			}},
		},
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "@sha256:")
}

func TestBuildInputConfigMap_CumulativeUsagePassthroughAndValidation(t *testing.T) {
	t.Parallel()

	forger := &workercore.ModelDeploymentForger{
		ObjectMeta: meta.ObjectMeta{
			Name:      "qwen-usage-forger",
			Namespace: "default",
			UID:       "forger-usage-uid-1",
		},
	}
	key := sampleValidKernelKey(t, modelkernelkey.OpFamilyRMSNorm)

	baseReq := ForgeRequest{
		SchemaVersion:    ForgeRequestSchemaVersion,
		Engine:           "vLLM",
		EngineVersion:    "0.8.5",
		Manufacturer:     "nvidia",
		Architecture:     "sm_90a",
		TargetKernelKeys: []string{key},
		MinSpeedupRatio:  1.05,
		Atol:             1e-2,
		Rtol:             1e-2,
	}

	// Nil CumulativeUsage must omit "cumulativeUsage" from forge-request.json.
	cmNil, _, err := BuildInputConfigMap(InputConfigMapSpec{
		Forger:     forger,
		Name:       "cm-no-usage",
		RoleName:   "decode",
		Generation: 1,
		Request:    baseReq,
	})
	require.NoError(t, err)
	require.NotContains(t, cmNil.Data[ForgeRequestFileName], "cumulativeUsage")

	// Populated CumulativeUsage must round-trip cleanly into forge-request.json.
	withUsage := baseReq
	withUsage.CumulativeUsage = &ForgeRequestCumulativeUsage{
		InputTokens:     12000,
		OutputTokens:    3500,
		ReasoningTokens: 800,
		TotalTokens:     15500,
		ModelCalls:      6,
		CostMicrousd:    24500,
		WallTimeMs:      91000,
	}
	cmUsage, _, err := BuildInputConfigMap(InputConfigMapSpec{
		Forger:     forger,
		Name:       "cm-with-usage",
		RoleName:   "decode",
		Generation: 2,
		Request:    withUsage,
	})
	require.NoError(t, err)
	require.Contains(t, cmUsage.Data[ForgeRequestFileName], `"cumulativeUsage"`)

	var decoded ForgeRequest
	require.NoError(t, json.Unmarshal([]byte(cmUsage.Data[ForgeRequestFileName]), &decoded))
	require.NotNil(t, decoded.CumulativeUsage)
	require.Equal(t, withUsage.CumulativeUsage, decoded.CumulativeUsage)

	// Negative cumulative usage fields must fail validation.
	negReq := baseReq
	negReq.CumulativeUsage = &ForgeRequestCumulativeUsage{TotalTokens: -1}
	_, _, err = BuildInputConfigMap(InputConfigMapSpec{
		Forger:     forger,
		Name:       "cm-neg-usage",
		RoleName:   "decode",
		Generation: 3,
		Request:    negReq,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "cumulativeUsage")
}

func TestBuildSandboxPod_TmpSizeLimitAndDeviceAotPolicy(t *testing.T) {
	t.Parallel()

	forger := &workercore.ModelDeploymentForger{
		ObjectMeta: meta.ObjectMeta{
			Name:      "qwen-aot-forger",
			Namespace: "default",
			UID:       "forger-aot-uid-1",
		},
	}
	hw := modelkernelkey.NodeHardware{
		Manufacturer:   "nvidia",
		Arch:           "sm_90a",
		SelectorLabels: map[string]string{"feature.node.kubernetes.io/pci-10de.present": "true"},
	}

	baseExternalSpec := func() SandboxPodSpec {
		return SandboxPodSpec{
			Forger:             forger,
			Name:               "sb-aot-ext",
			RoleName:           "decode",
			Generation:         1,
			InputConfigMapName: "cm-1",
			EntranceQueue:      "nvidia-h100-lq",
			Manufacturer:       "nvidia",
			Hardware:           hw,
			OperatorImage:      "gpustack/gpustack-operator:v1",
			EngineImage:        "vllm/vllm-openai:v0.8.5",
			SandboxSpec: workercore.ModelDeploymentForgerSandboxSpec{
				RunnerMode: workercore.ModelDeploymentForgerRunnerModeExternal,
				Runner: &workercore.ModelDeploymentForgerSandboxRunner{
					Image: "registry.local/forge-runner:v2",
				},
			},
		}
	}

	t.Run("default tmpSizeLimit is 4Gi and default verifier policy envs are injected", func(t *testing.T) {
		t.Parallel()
		pod, err := BuildSandboxPod(baseExternalSpec())
		require.NoError(t, err)

		var tmpVol *core.Volume
		for i := range pod.Spec.Volumes {
			if pod.Spec.Volumes[i].Name == TmpVolumeName {
				tmpVol = &pod.Spec.Volumes[i]
			}
		}
		require.NotNil(t, tmpVol)
		require.True(t, resource.MustParse("4Gi").Equal(*tmpVol.EmptyDir.SizeLimit))

		verifier := initContainerByName(t, pod, VerifierContainerName)
		require.Equal(t, VerifierContainerName, verifier.Name)
		envMap := map[string]string{}
		for _, ev := range verifier.Env {
			envMap[ev.Name] = ev.Value
		}
		require.Equal(t, "67108864", envMap[EnvKernelMaxWorkspaceBytes])
		require.Equal(t, "1", envMap[EnvKernelEnableDeviceAot])
		require.Equal(t, "2147483648", envMap[EnvForgeOutputSizeLimitBytes])
		require.Equal(t, EnginePluginMountPath, envMap[EnvForgeEnginePluginDir])
		require.Equal(t, "1", envMap[EnvForgeRequireEngineNativeBaseline])
	})

	t.Run("custom tmpSizeLimit and explicit policy overrides wire cleanly", func(t *testing.T) {
		t.Parallel()
		spec := baseExternalSpec()
		spec.SandboxSpec.TmpSizeLimit = ptr.To(resource.MustParse("16Gi"))
		spec.EnableDeviceAotArtifacts = ptr.To(false)
		spec.MaxKernelWorkspaceBytes = ptr.To(int64(32 << 20))
		pod, err := BuildSandboxPod(spec)
		require.NoError(t, err)

		var tmpVol *core.Volume
		for i := range pod.Spec.Volumes {
			if pod.Spec.Volumes[i].Name == TmpVolumeName {
				tmpVol = &pod.Spec.Volumes[i]
			}
		}
		require.NotNil(t, tmpVol)
		require.True(t, resource.MustParse("16Gi").Equal(*tmpVol.EmptyDir.SizeLimit))

		verifier := initContainerByName(t, pod, VerifierContainerName)
		envMap := map[string]string{}
		for _, ev := range verifier.Env {
			envMap[ev.Name] = ev.Value
		}
		require.Equal(t, "33554432", envMap[EnvKernelMaxWorkspaceBytes])
		require.Equal(t, "0", envMap[EnvKernelEnableDeviceAot])
	})

	t.Run("Mock verifier receives explicit CLI policy flags", func(t *testing.T) {
		t.Parallel()
		spec := baseExternalSpec()
		spec.SandboxSpec.RunnerMode = workercore.ModelDeploymentForgerRunnerModeMock
		spec.SandboxSpec.Runner = nil
		spec.EnableDeviceAotArtifacts = ptr.To(false)
		spec.MaxKernelWorkspaceBytes = ptr.To(int64(16 << 20))
		pod, err := BuildSandboxPod(spec)
		require.NoError(t, err)

		verifier := pod.Spec.InitContainers[1]
		require.Equal(t, VerifierContainerName, verifier.Name)
		require.Contains(t, verifier.Args, "--max-kernel-workspace-bytes")
		require.Contains(t, verifier.Args, "16777216")
		require.Contains(t, verifier.Args, "--enable-device-aot-artifacts=false")
	})

	t.Run("out-of-bounds tmpSizeLimit is rejected", func(t *testing.T) {
		t.Parallel()
		for _, bad := range []string{"1Gi", "64Gi"} {
			spec := baseExternalSpec()
			spec.SandboxSpec.TmpSizeLimit = ptr.To(resource.MustParse(bad))
			_, err := BuildSandboxPod(spec)
			require.Error(t, err)
			require.Contains(t, err.Error(), "tmpSizeLimit")
		}
	})

	t.Run("runtimeClassName propagates when configured and stays nil when empty", func(t *testing.T) {
		t.Parallel()
		spec := baseExternalSpec()
		podDefault, err := BuildSandboxPod(spec)
		require.NoError(t, err)
		require.Nil(t, podDefault.Spec.RuntimeClassName)

		spec.RuntimeClassName = "nvidia"
		podWithRC, err := BuildSandboxPod(spec)
		require.NoError(t, err)
		require.NotNil(t, podWithRC.Spec.RuntimeClassName)
		require.Equal(t, "nvidia", *podWithRC.Spec.RuntimeClassName)
	})

	t.Run("resolved engineImageDigest pins runner env while keeping verifier image tag-only", func(t *testing.T) {
		t.Parallel()
		digest := "sha256:" + strings.Repeat("a", 64)
		cases := []struct {
			name              string
			engineImage       string
			engineImageDigest string
			wantVerifierImage string
			wantRunnerEnv     string
		}{
			{
				name:              "tag-only image with resolved digest",
				engineImage:       "gpustack/runner:cuda13.0-vllm0.34.0",
				engineImageDigest: digest,
				wantVerifierImage: "gpustack/runner:cuda13.0-vllm0.34.0",
				wantRunnerEnv:     "gpustack/runner:cuda13.0-vllm0.34.0@" + digest,
			},
			{
				name:              "already-pinned image does not double append digest",
				engineImage:       "gpustack/runner:cuda13.0-vllm0.34.0@" + digest,
				engineImageDigest: "sha256:" + strings.Repeat("b", 64),
				wantVerifierImage: "gpustack/runner:cuda13.0-vllm0.34.0@" + digest,
				wantRunnerEnv:     "gpustack/runner:cuda13.0-vllm0.34.0@" + digest,
			},
			{
				name:              "tag-only image with empty digest stays unchanged",
				engineImage:       "gpustack/runner:cuda13.0-vllm0.34.0",
				engineImageDigest: "",
				wantVerifierImage: "gpustack/runner:cuda13.0-vllm0.34.0",
				wantRunnerEnv:     "gpustack/runner:cuda13.0-vllm0.34.0",
			},
			{
				name:              "tag-only image with invalid digest stays unchanged",
				engineImage:       "gpustack/runner:cuda13.0-vllm0.34.0",
				engineImageDigest: "not-a-digest",
				wantVerifierImage: "gpustack/runner:cuda13.0-vllm0.34.0",
				wantRunnerEnv:     "gpustack/runner:cuda13.0-vllm0.34.0",
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				spec := baseExternalSpec()
				spec.EngineImage = tc.engineImage
				spec.EngineImageDigest = tc.engineImageDigest
				pod, err := BuildSandboxPod(spec)
				require.NoError(t, err)

				runner := initContainerByName(t, pod, RunnerContainerName)
				require.Equal(t, RunnerContainerName, runner.Name)
				envMap := map[string]string{}
				for _, ev := range runner.Env {
					envMap[ev.Name] = ev.Value
				}
				require.Equal(t, tc.wantRunnerEnv, envMap[EnvForgeEngineImage])

				verifier := initContainerByName(t, pod, VerifierContainerName)
				require.Equal(t, VerifierContainerName, verifier.Name)
				require.Equal(t, tc.wantVerifierImage, verifier.Image)
			})
		}
	})
}

func TestBuildInputConfigMap_CaptureUnitsProjectionAndBudget(t *testing.T) {
	t.Parallel()

	forger := &workercore.ModelDeploymentForger{
		ObjectMeta: meta.ObjectMeta{
			Name:      "mdf-capture",
			Namespace: "default",
			UID:       "forger-uid-1",
		},
	}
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

	unit := json.RawMessage(`{
		"schemaVersion": "gpustack-forge-capture/v1",
		"captureId": "cap:fx_01",
		"kind": "fx_subgraph",
		"localKernelKey": "` + fxKey + `",
		"irHash16": "0123456789abcdef",
		"nodes": [{"target": "aten.silu"}, {"target": "aten.mul"}]
	}`)

	cm, items, err := BuildInputConfigMap(InputConfigMapSpec{
		Forger:     forger,
		Name:       "mdf-capture-input",
		RoleName:   "decode",
		Generation: 1,
		Request: ForgeRequest{
			Engine:           "vllm",
			EngineVersion:    "0.8.5",
			Manufacturer:     "nvidia",
			Architecture:     "sm_90a",
			TargetKernelKeys: []string{fxKey},
			MinSpeedupRatio:  1.05,
			Atol:             1e-2,
			Rtol:             1e-2,
			CaptureUnits:     []json.RawMessage{unit},
		},
		CaptureUnits: []json.RawMessage{unit},
	})
	require.NoError(t, err)
	require.Contains(t, cm.Data, "cu-cap_fx_01.json")
	require.Equal(t, items, ConfigMapVolumeItems(cm))

	foundProjection := false
	for _, it := range items {
		if it.Key == "cu-cap_fx_01.json" {
			foundProjection = true
			require.Equal(t, "capture-units/cap_fx_01.json", it.Path)
		}
	}
	require.True(t, foundProjection)

	// Invalid CaptureUnit fails closed.
	badUnit := json.RawMessage(`{"schemaVersion":"gpustack-forge-capture/v1","captureId":"bad","kind":"fx_subgraph","localKernelKey":"` + fxKey + `","nodes":[{"target":"aten.silu"}]}`)
	_, _, err = BuildInputConfigMap(InputConfigMapSpec{
		Forger:     forger,
		Name:       "mdf-capture-bad",
		RoleName:   "decode",
		Generation: 1,
		Request: ForgeRequest{
			Engine:           "vllm",
			EngineVersion:    "0.8.5",
			Manufacturer:     "nvidia",
			Architecture:     "sm_90a",
			TargetKernelKeys: []string{fxKey},
			MinSpeedupRatio:  1.05,
			Atol:             1e-2,
			Rtol:             1e-2,
		},
		CaptureUnits: []json.RawMessage{badUnit},
	})
	require.ErrorContains(t, err, "nodes length 1")
}

func TestBuildSandboxPod_EnginePluginStagingAndKillSwitch(t *testing.T) {
	t.Parallel()

	volumeByName := func(pod *core.Pod) map[string]core.Volume {
		out := make(map[string]core.Volume, len(pod.Spec.Volumes))
		for _, v := range pod.Spec.Volumes {
			out[v.Name] = v
		}
		return out
	}
	mountByName := func(c core.Container) map[string]core.VolumeMount {
		out := make(map[string]core.VolumeMount, len(c.VolumeMounts))
		for _, m := range c.VolumeMounts {
			out[m.Name] = m
		}
		return out
	}
	envValues := func(c core.Container) map[string]string {
		out := make(map[string]string, len(c.Env))
		for _, e := range c.Env {
			out[e.Name] = e.Value
		}
		return out
	}

	forger := &workercore.ModelDeploymentForger{
		ObjectMeta: meta.ObjectMeta{
			Name:      "mdf-plugin",
			Namespace: "default",
			UID:       "uid-plugin",
		},
	}
	hw := modelkernelkey.NodeHardware{
		Manufacturer:   "nvidia",
		Arch:           "sm_90a",
		SelectorLabels: map[string]string{"gpu.arch": "sm_90a"},
	}
	baseSpec := func(mode workercore.ModelDeploymentForgerRunnerMode, enabled *bool) SandboxPodSpec {
		var runner *workercore.ModelDeploymentForgerSandboxRunner
		if mode == workercore.ModelDeploymentForgerRunnerModeExternal {
			runner = &workercore.ModelDeploymentForgerSandboxRunner{
				Image:           "registry.local/runner:v1.0.0",
				ImagePullPolicy: core.PullIfNotPresent,
			}
		}
		return SandboxPodSpec{
			Forger:             forger,
			Name:               "sb-plugin",
			RoleName:           "decode",
			Generation:         1,
			InputConfigMapName: "cm-1",
			EntranceQueue:      "lq-1",
			Hardware:           hw,
			OperatorImage:      "gpustack/operator:v1.0.0",
			EngineImage:        "vllm/vllm-openai:v0.8.5",
			SandboxSpec: workercore.ModelDeploymentForgerSandboxSpec{
				RunnerMode: mode,
				Runner:     runner,
			},
			EnableEnginePlugin: enabled,
		}
	}

	// External mode enabled (default nil and explicit true): stages forgevo bundle via
	// stage-engine-plugin BEFORE forge-baseline, forge-runner, and forge-verifier, mounting
	// forge-engine-plugin readOnly=true in all three consumers (trust boundary).
	podEnabled, err := BuildSandboxPod(baseSpec(workercore.ModelDeploymentForgerRunnerModeExternal, nil))
	require.NoError(t, err)
	assertRestrictedPSACompliant(t, podEnabled)
	require.Len(t, podEnabled.Spec.InitContainers, 4)
	stageCtr := podEnabled.Spec.InitContainers[0]
	require.Equal(t, StageEnginePluginContainerName, stageCtr.Name)
	require.Equal(t, "registry.local/runner:v1.0.0", stageCtr.Image)
	require.Equal(t, []string{"/bin/sh", "-c", StageEnginePluginScript}, stageCtr.Command)
	require.Empty(t, stageCtr.Resources.Requests)
	require.Empty(t, stageCtr.Resources.Limits)
	require.True(t, *stageCtr.SecurityContext.ReadOnlyRootFilesystem)
	require.False(t, *stageCtr.SecurityContext.AllowPrivilegeEscalation)
	require.Equal(t, []core.Capability{"ALL"}, stageCtr.SecurityContext.Capabilities.Drop)

	baselineCtr := podEnabled.Spec.InitContainers[1]
	require.Equal(t, BaselineContainerName, baselineCtr.Name)
	require.Equal(t, "vllm/vllm-openai:v0.8.5", baselineCtr.Image)
	require.Equal(t, []string{"python3", "-m", "forgevo_verifier", "baseline"}, baselineCtr.Command)
	require.Equal(t, EnginePluginPythonPath, envValues(baselineCtr)[envPythonPath])
	require.Equal(t, "1", envValues(baselineCtr)[envPythonDontWriteBytecode])
	require.Equal(t, "1", envValues(baselineCtr)[EnvForgeRequireEngineNativeBaseline])
	require.Equal(t, "/tmp/forge-baseline-triton", envValues(baselineCtr)["TRITON_CACHE_DIR"])
	baselinePluginMount, ok := mountByName(baselineCtr)[EnginePluginVolumeName]
	require.True(t, ok, "forge-baseline must mount forge-engine-plugin")
	require.True(t, baselinePluginMount.ReadOnly, "forge-baseline must mount forge-engine-plugin readOnly=true")
	require.Equal(t, EnginePluginMountPath, baselinePluginMount.MountPath)
	require.Contains(t, mountByName(baselineCtr), BaselineVolumeName)
	require.False(t, mountByName(baselineCtr)[BaselineVolumeName].ReadOnly)
	require.NotContains(t, mountByName(baselineCtr), OutputVolumeName)
	require.NotContains(t, mountByName(baselineCtr), VerifiedVolumeName)

	baselineVol, ok := volumeByName(podEnabled)[BaselineVolumeName]
	require.True(t, ok)
	require.NotNil(t, baselineVol.EmptyDir)
	require.True(t, resource.MustParse("16Mi").Equal(*baselineVol.EmptyDir.SizeLimit))

	runnerCtr := podEnabled.Spec.InitContainers[2]
	require.Equal(t, RunnerContainerName, runnerCtr.Name)
	require.Equal(t, path.Join(BaselineMountPath, BaselineFileName), envValues(runnerCtr)[EnvForgeBaselineFile])
	runnerPluginMount, ok := mountByName(runnerCtr)[EnginePluginVolumeName]
	require.True(t, ok, "forge-runner must mount forge-engine-plugin")
	require.True(t, runnerPluginMount.ReadOnly, "forge-runner must mount forge-engine-plugin readOnly=true")
	require.Equal(t, EnginePluginMountPath, runnerPluginMount.MountPath)
	runnerBaselineMount, ok := mountByName(runnerCtr)[BaselineVolumeName]
	require.True(t, ok)
	require.True(t, runnerBaselineMount.ReadOnly)

	pluginVol, ok := volumeByName(podEnabled)[EnginePluginVolumeName]
	require.True(t, ok)
	require.NotNil(t, pluginVol.EmptyDir)
	require.True(t, resource.MustParse("32Mi").Equal(*pluginVol.EmptyDir.SizeLimit))

	verifierCtr := podEnabled.Spec.InitContainers[3]
	require.Equal(t, VerifierContainerName, verifierCtr.Name)
	require.Equal(t, []string{"python3", "-m", "forgevo_verifier", "verify"}, verifierCtr.Command)
	require.Equal(t, EnginePluginPythonPath, envValues(verifierCtr)[envPythonPath])
	require.Equal(t, "1", envValues(verifierCtr)[envPythonDontWriteBytecode])
	require.Equal(t, EnginePluginMountPath, envValues(verifierCtr)[EnvForgeEnginePluginDir])
	require.Equal(t, "1", envValues(verifierCtr)[EnvForgeRequireEngineNativeBaseline])
	require.NotContains(t, mountByName(verifierCtr), BaselineVolumeName)
	verifierPluginMount, ok := mountByName(verifierCtr)[EnginePluginVolumeName]
	require.True(t, ok, "forge-verifier must mount forge-engine-plugin")
	require.True(t, verifierPluginMount.ReadOnly, "forge-verifier must mount forge-engine-plugin readOnly=true")
	require.Equal(t, EnginePluginMountPath, verifierPluginMount.MountPath)

	// External mode disabled (EnableEnginePlugin = false): omits plugin & baseline volumes, initContainers, and verifier env/mount,
	// and fails closed explicitly with ENGINE_PLUGIN_REQUIRED rather than importing forgevo_verifier.
	podDisabled, err := BuildSandboxPod(baseSpec(workercore.ModelDeploymentForgerRunnerModeExternal, ptr.To(false)))
	require.NoError(t, err)
	require.Len(t, podDisabled.Spec.InitContainers, 2)
	require.NotContains(t, volumeByName(podDisabled), EnginePluginVolumeName)
	require.NotContains(t, volumeByName(podDisabled), BaselineVolumeName)
	require.NotContains(t, envValues(podDisabled.Spec.InitContainers[1]), EnvForgeEnginePluginDir)
	require.Equal(t, "python3", podDisabled.Spec.InitContainers[1].Command[0])
	require.Contains(t, strings.Join(podDisabled.Spec.InitContainers[1].Command, " "), "ENGINE_PLUGIN_REQUIRED")

	// Mock mode: never stages engine plugin or forge-baseline even when enabled.
	podMock, err := BuildSandboxPod(baseSpec(workercore.ModelDeploymentForgerRunnerModeMock, ptr.To(true)))
	require.NoError(t, err)
	require.Len(t, podMock.Spec.InitContainers, 2)
	require.NotContains(t, volumeByName(podMock), EnginePluginVolumeName)
	require.NotContains(t, volumeByName(podMock), BaselineVolumeName)
}

func initContainerByName(t *testing.T, pod *core.Pod, name string) core.Container {
	t.Helper()
	for _, ctr := range pod.Spec.InitContainers {
		if ctr.Name == name {
			return ctr
		}
	}
	t.Fatalf("initContainer %q not found in pod %q", name, pod.Name)
	return core.Container{}
}

func TestBuildInputConfigMap_SecondaryEvictionRetainsModelProfileAndCaptureUnits(t *testing.T) {
	t.Parallel()

	forger := &workercore.ModelDeploymentForger{
		ObjectMeta: meta.ObjectMeta{
			Name:      "mdf-evict",
			Namespace: "default",
			UID:       "forger-uid-evict",
		},
	}
	key := "vllm/0.34/nvidia/sm_89/rmsnorm/0123456789abcdef"
	captureUnit := json.RawMessage(
		`{"schemaVersion":"` + CaptureUnitSchemaVersion + `","captureId":"cap_rms","kind":"custom_op","localKernelKey":"` +
			key + `","targetOp":"vllm._custom_ops.rms_norm"}`,
	)

	spans := make([]ForgeTimelineSpan, 0, 80)
	for i := range 80 {
		spans = append(spans, ForgeTimelineSpan{
			LocalKernelKey: key,
			StartUs:        float64(i * 10),
			EndUs:          float64(i*10 + 5),
		})
	}
	rows := make([]ForgeStageBucketRow, 0, 40)
	for range 40 {
		lat := 2.5
		rows = append(rows, ForgeStageBucketRow{
			StageID:               "step",
			RankID:                0,
			LocalKernelKey:        key,
			BucketID:              "num_tokens=1",
			CallsPerStep:          1.0,
			StockLatencyUsPerCall: &lat,
		})
	}
	hidden := int64(4096)
	padRef := "def run(x):\n" + strings.Repeat("# padding_line_for_budget_pressure_testing\n", 11860)
	def := Definition{
		Name:           "rmsnorm_4096",
		OpType:         modelkernelkey.OpFamilyRMSNorm,
		LocalKernelKey: key,
		Axes: map[string]AxisSpec{
			"hidden_size": {Type: "const", Value: &hidden},
			"num_tokens":  {Type: "var"},
		},
		Inputs:    map[string]TensorSpec{"x": {Shape: []string{"num_tokens", "hidden_size"}, Dtype: "bfloat16"}},
		Outputs:   map[string]TensorSpec{"out": {Shape: []string{"num_tokens", "hidden_size"}, Dtype: "bfloat16"}},
		Reference: padRef,
	}
	wl := Workload{
		UUID:               "wl-keep",
		Definition:         "rmsnorm_4096",
		Axes:               map[string]int64{"num_tokens": 1},
		Inputs:             map[string]WorkloadInput{"x": {Type: "random"}},
		ObservedDurationUs: 2.1,
		CallCount:          1,
	}
	sharePair := [2]float64{0.1, 0.2}
	bucketMap := map[string]float64{"num_tokens=1": 2.1}
	for i := 2; i <= 40; i++ {
		bucketMap["num_tokens="+strings.Repeat("0", 0)+string(rune('a'+(i%26)))+strings.Repeat("x", 40)+string(rune('0'+(i/10)))+string(rune('0'+(i%10)))] = 8.4
	}
	cm, _, err := BuildInputConfigMap(InputConfigMapSpec{
		Forger:     forger,
		Name:       "cm-evict",
		RoleName:   "decode",
		Generation: 1,
		Request: ForgeRequest{
			SchemaVersion:    ForgeRequestSchemaVersion,
			Engine:           "vllm",
			EngineVersion:    "0.34.0",
			Manufacturer:     "nvidia",
			Architecture:     "sm_89",
			TargetKernelKeys: []string{key},
			BaselineLatenciesUs: map[string]float64{
				key: 2.1,
			},
			BucketBaselineLatenciesUs: map[string]map[string]float64{
				key: bucketMap,
			},
			ModelProfile: &ForgeModelProfile{
				ModelClass: "Qwen3ForCausalLM",
				NumLayers:  36,
			},
			TrafficSnapshot: &ForgeTrafficSnapshot{
				WindowSeconds:              1.0,
				Role:                       "decode",
				Phase:                      "decode",
				RankGroup:                  "rank-0",
				WindowElapsedUs:            1000,
				StepCount:                  4,
				StageBaselines:             []ForgeStageBaseline{{StageID: "step", StepCount: 4, StageElapsedUsPerStep: 250}},
				StageBucketRows:            rows,
				StockSpans:                 spans,
				NonOverlappedShareInterval: ForgeShareInterval{Tuple: &sharePair},
			},
			MinSpeedupRatio: 1.05,
			Atol:            1e-2,
			Rtol:            1e-2,
			CaptureUnits:    []json.RawMessage{captureUnit},
		},
		Definitions:  []Definition{def},
		Workloads:    []Workload{wl},
		CaptureUnits: []json.RawMessage{captureUnit},
	})
	require.NoError(t, err)
	var req ForgeRequest
	require.NoError(t, json.Unmarshal([]byte(cm.Data[ForgeRequestFileName]), &req))
	require.NotNil(t, req.ModelProfile)
	require.Equal(t, "Qwen3ForCausalLM", req.ModelProfile.ModelClass)
	require.Len(t, req.CaptureUnits, 1)
	require.Empty(t, req.TrafficSnapshot.StockSpans)
	require.Empty(t, req.TrafficSnapshot.StageBucketRows)
	require.Equal(t, map[string]float64{"num_tokens=1": 2.1}, req.BucketBaselineLatenciesUs[key])
}

func TestDeriveRunnerWallTimeBudgetSeconds(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		deadline int64
		want     int64
	}{
		{name: "zero uses default 75m -> 45m", deadline: 0, want: 2700},
		{name: "negative uses default 75m -> 45m", deadline: -10, want: 2700},
		{name: "min valid 60s reserves 40pct", deadline: 60, want: 36},
		{name: "15m reserves 6m", deadline: 900, want: 540},
		{name: "30m reserves 12m", deadline: 1800, want: 1080},
		{name: "60m reserves 24m", deadline: 3600, want: 2160},
		{name: "default 75m reserves 30m -> 45m", deadline: 4500, want: 2700},
		{name: "90m caps headroom at 30m -> 60m", deadline: 5400, want: 3600},
		{name: "120m caps headroom at 30m -> 90m", deadline: 7200, want: 5400},
		{name: "max 4h caps headroom at 30m -> 3.5h", deadline: 14400, want: 12600},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := DeriveRunnerWallTimeBudgetSeconds(tc.deadline)
			require.Equal(t, tc.want, got)
			effectiveDeadline := tc.deadline
			if effectiveDeadline <= 0 {
				effectiveDeadline = DefaultSandboxTimeoutSeconds
			}
			require.Greater(t, got, int64(0))
			require.Less(t, got, effectiveDeadline)
		})
	}
}

func TestBuildSandboxPod_AMDInjectsRocmNoInterceptEnvOnlyOnBaselineAndVerifier(t *testing.T) {
	t.Parallel()

	forger := sampleForger()
	amdHW := modelkernelkey.NodeHardware{
		Key:          "amd-mi300x",
		Manufacturer: nodefeature.ManufacturerAMD,
		Arch:         "gfx942",
		SelectorLabels: map[string]string{
			"feature.node.kubernetes.io/gpustack-acceleratable-amd-mi300x": "true",
		},
	}

	pod, err := BuildSandboxPod(SandboxPodSpec{
		Forger:             forger,
		Name:               "qwen-amd-sb-1",
		RoleName:           "decode",
		Generation:         1,
		InputConfigMapName: "qwen-amd-input-1",
		EntranceQueue:      "amd-mi300x-lq",
		Manufacturer:       "amd",
		Hardware:           amdHW,
		OperatorImage:      "gpustack/operator:v1.0.0",
		EngineImage:        "gpustack/runner:rocm10.1-vllm0.36.0",
		SandboxSpec: workercore.ModelDeploymentForgerSandboxSpec{
			RunnerMode: workercore.ModelDeploymentForgerRunnerModeExternal,
			Runner: &workercore.ModelDeploymentForgerSandboxRunner{
				Image: "gpustack/forgevo:v0.2.0-rocm10.1",
			},
		},
	})
	require.NoError(t, err)
	assertRestrictedPSACompliant(t, pod)

	envMap := func(ctr core.Container) map[string]string {
		out := make(map[string]string, len(ctr.Env))
		for _, e := range ctr.Env {
			out[e.Name] = e.Value
		}
		return out
	}

	wantROCmEnv := map[string]string{
		"HSA_TOOLS_DISABLE_REGISTER":                   "1",
		"ROCPROFILER_REGISTER_ENABLED":                 "0",
		"ROCPROFILER_SET_ROCPROFILER_REGISTER_LIBRARY": "0",
	}

	for _, name := range []string{BaselineContainerName, VerifierContainerName} {
		got := envMap(initContainerByName(t, pod, name))
		for k, v := range wantROCmEnv {
			require.Equal(t, v, got[k], "container %q missing %s=%s", name, k, v)
		}
	}

	for _, name := range []string{StageEnginePluginContainerName, RunnerContainerName} {
		got := envMap(initContainerByName(t, pod, name))
		for k := range wantROCmEnv {
			require.NotContains(t, got, k, "container %q must not carry %s", name, k)
		}
	}
	holdEnv := envMap(pod.Spec.Containers[0])
	for k := range wantROCmEnv {
		require.NotContains(t, holdEnv, k, "container %q must not carry %s", HoldContainerName, k)
	}
}

func TestBuildSandboxPod_NvidiaEnvUnchanged(t *testing.T) {
	t.Parallel()

	forger := sampleForger()
	nvidiaHW := modelkernelkey.NodeHardware{
		Key:          "nvidia-h100",
		Manufacturer: nodefeature.ManufacturerNVIDIA,
		Arch:         "sm_90",
		SelectorLabels: map[string]string{
			"feature.node.kubernetes.io/gpustack-acceleratable-nvidia-h100": "true",
		},
	}

	pod, err := BuildSandboxPod(SandboxPodSpec{
		Forger:             forger,
		Name:               "qwen-nvidia-sb-1",
		RoleName:           "decode",
		Generation:         1,
		InputConfigMapName: "qwen-nvidia-input-1",
		EntranceQueue:      "nvidia-h100-lq",
		Manufacturer:       "nvidia",
		Hardware:           nvidiaHW,
		OperatorImage:      "gpustack/operator:v1.0.0",
		EngineImage:        "gpustack/runner:cuda12.9-vllm0.36.0",
		SandboxSpec: workercore.ModelDeploymentForgerSandboxSpec{
			RunnerMode: workercore.ModelDeploymentForgerRunnerModeExternal,
			Runner: &workercore.ModelDeploymentForgerSandboxRunner{
				Image: "gpustack/forgevo:v0.2.0-cuda12.9",
			},
		},
	})
	require.NoError(t, err)
	assertRestrictedPSACompliant(t, pod)

	for _, name := range []string{BaselineContainerName, VerifierContainerName} {
		ctr := initContainerByName(t, pod, name)
		for _, e := range ctr.Env {
			require.NotEqual(t, "HSA_TOOLS_DISABLE_REGISTER", e.Name)
			require.False(t, strings.HasPrefix(e.Name, "ROCPROFILER_"), "unexpected ROCm env %q on NVIDIA %q", e.Name, name)
		}
	}
}

func TestBuildSandboxPod_ExternalManufacturerResolutionWithAcceleratorResourceName(t *testing.T) {
	t.Parallel()

	forger := sampleForger()
	cases := []struct {
		name         string
		manufacturer string
		wantErr      bool
		wantROCmEnv  bool
	}{
		{
			name:         "empty manufacturer fails when AcceleratorResourceName is set",
			manufacturer: "",
			wantErr:      true,
		},
		{
			name:         "unknown manufacturer fails when AcceleratorResourceName is set",
			manufacturer: "unknown-vendor",
			wantErr:      true,
		},
		{
			name:         "valid AMD manufacturer succeeds and injects ROCm env",
			manufacturer: "amd",
			wantErr:      false,
			wantROCmEnv:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			pod, err := BuildSandboxPod(SandboxPodSpec{
				Forger:                  forger,
				Name:                    "qwen-accel-res-sb-1",
				RoleName:                "decode",
				Generation:              1,
				InputConfigMapName:      "qwen-accel-res-input-1",
				EntranceQueue:           "amd-mi300x-lq",
				Manufacturer:            tc.manufacturer,
				AcceleratorResourceName: core.ResourceName("amd.com/gpu"),
				Hardware: modelkernelkey.NodeHardware{
					Key:          "amd-mi300x",
					Manufacturer: tc.manufacturer,
					Arch:         "gfx942",
					SelectorLabels: map[string]string{
						"feature.node.kubernetes.io/gpustack-acceleratable-amd-mi300x": "true",
					},
				},
				OperatorImage: "gpustack/operator:v1.0.0",
				EngineImage:   "gpustack/runner:rocm10.1-vllm0.36.0",
				SandboxSpec: workercore.ModelDeploymentForgerSandboxSpec{
					RunnerMode: workercore.ModelDeploymentForgerRunnerModeExternal,
					Runner: &workercore.ModelDeploymentForgerSandboxRunner{
						Image: "gpustack/forgevo:v0.2.0-rocm10.1",
					},
				},
			})
			if tc.wantErr {
				require.Error(t, err)
				require.Nil(t, pod)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, pod)
			if tc.wantROCmEnv {
				for _, cname := range []string{BaselineContainerName, VerifierContainerName} {
					ctr := initContainerByName(t, pod, cname)
					envMap := make(map[string]string, len(ctr.Env))
					for _, e := range ctr.Env {
						envMap[e.Name] = e.Value
					}
					require.Equal(t, "1", envMap["HSA_TOOLS_DISABLE_REGISTER"])
					require.Equal(t, "0", envMap["ROCPROFILER_REGISTER_ENABLED"])
					require.Equal(t, "0", envMap["ROCPROFILER_SET_ROCPROFILER_REGISTER_LIBRARY"])
				}
			}
		})
	}
}

func TestBuildSandboxPod_BaselineTimeoutBudget(t *testing.T) {
	t.Parallel()

	forger := &workercore.ModelDeploymentForger{
		ObjectMeta: meta.ObjectMeta{
			Name:      "mdf-baseline-budget",
			Namespace: "default",
			UID:       "uid-baseline-budget",
		},
	}
	hw := modelkernelkey.NodeHardware{
		Manufacturer:   "nvidia",
		Arch:           "sm_90",
		SelectorLabels: map[string]string{"gpu.arch": "sm_90"},
	}

	cases := []struct {
		name           string
		activeDeadline int64
		wantTimeoutSec string
	}{
		{name: "below floor clamps to 30s", activeDeadline: 120, wantTimeoutSec: "30"},
		{name: "300s deadline yields 30s", activeDeadline: 300, wantTimeoutSec: "30"},
		{name: "900s deadline yields 90s", activeDeadline: 900, wantTimeoutSec: "90"},
		{name: "1800s deadline yields 180s", activeDeadline: 1800, wantTimeoutSec: "180"},
		{name: "4500s deadline clamps to 180s", activeDeadline: 4500, wantTimeoutSec: "180"},
		{name: "default deadline clamps to 180s", activeDeadline: 0, wantTimeoutSec: "180"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pod, err := BuildSandboxPod(SandboxPodSpec{
				Forger:             forger,
				Name:               "sb-baseline-budget",
				RoleName:           "decode",
				Generation:         1,
				InputConfigMapName: "cm-1",
				EntranceQueue:      "lq-1",
				Hardware:           hw,
				OperatorImage:      "gpustack/operator:v1.0.0",
				EngineImage:        "lmsysorg/sglang:v1.0.1",
				SandboxSpec: workercore.ModelDeploymentForgerSandboxSpec{
					ActiveDeadlineSeconds: tc.activeDeadline,
					RunnerMode:            workercore.ModelDeploymentForgerRunnerModeExternal,
					Runner: &workercore.ModelDeploymentForgerSandboxRunner{
						Image: "registry.local/runner:v1.0.0",
					},
				},
			})
			require.NoError(t, err)

			baselineCtr := initContainerByName(t, pod, BaselineContainerName)
			var gotEnv string
			for _, envVar := range baselineCtr.Env {
				if envVar.Name == EnvForgeBaselineTimeoutSeconds {
					gotEnv = envVar.Value
					break
				}
			}
			require.Equal(t, tc.wantTimeoutSec, gotEnv)

			var gotArg string
			for i := 0; i+1 < len(baselineCtr.Args); i++ {
				if baselineCtr.Args[i] == "--timeout-seconds" {
					gotArg = baselineCtr.Args[i+1]
					break
				}
			}
			require.Equal(t, tc.wantTimeoutSec, gotArg)
		})
	}
}
