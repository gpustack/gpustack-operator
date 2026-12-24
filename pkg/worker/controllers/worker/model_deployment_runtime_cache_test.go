package worker

import (
	"path"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	core "k8s.io/api/core/v1"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
)

// The environment names an engine's startup caches honor, the subdirectory each one owns, and
// its isolation tier inside the cache mount.
//
// The names are spelled out here rather than taken from the implementation so that a change to
// either side is a visible difference: an upstream cache that moved to another variable would
// otherwise silently keep pointing at the container's writable layer.
var runtimeCacheEnvLayout = []struct {
	name   string
	subDir string
	scope  modelDeploymentRuntimeCacheScope
}{
	{name: "HF_HUB_CACHE", subDir: "hf-hub", scope: modelDeploymentRuntimeCacheScopeModel},
	{name: "HF_XET_CACHE", subDir: "xet", scope: modelDeploymentRuntimeCacheScopeModel},
	{name: "PIP_CACHE_DIR", subDir: "pip", scope: modelDeploymentRuntimeCacheScopeModel},
	{name: "TORCH_HOME", subDir: "torch", scope: modelDeploymentRuntimeCacheScopeModel},
	{name: "FLASHINFER_WORKSPACE_BASE", subDir: "flashinfer", scope: modelDeploymentRuntimeCacheScopeJIT},
	{name: "TORCHINDUCTOR_CACHE_DIR", subDir: "inductor", scope: modelDeploymentRuntimeCacheScopeCompile},
	{name: "TRITON_CACHE_DIR", subDir: "triton", scope: modelDeploymentRuntimeCacheScopeJIT},
	{name: "DG_JIT_CACHE_DIR", subDir: "deep_gemm", scope: modelDeploymentRuntimeCacheScopeJIT},
	{name: "TORCH_EXTENSIONS_DIR", subDir: "torch-extensions", scope: modelDeploymentRuntimeCacheScopeJIT},
	{name: "TVM_FFI_CACHE_DIR", subDir: "tvm-ffi", scope: modelDeploymentRuntimeCacheScopeJIT},
	{name: "CUDA_CACHE_PATH", subDir: "nv", scope: modelDeploymentRuntimeCacheScopeJIT},
	{name: "AITER_JIT_DIR", subDir: "aiter", scope: modelDeploymentRuntimeCacheScopeJIT},
	{name: "MIOPEN_USER_DB_PATH", subDir: "miopen/db", scope: modelDeploymentRuntimeCacheScopeJIT},
	{name: "MIOPEN_CUSTOM_CACHE_DIR", subDir: "miopen/cache", scope: modelDeploymentRuntimeCacheScopeJIT},
	{name: "CCACHE_DIR", subDir: "ccache", scope: modelDeploymentRuntimeCacheScopeJIT},
}

func expectedRuntimeCachePath(layout modelDeploymentCompileCacheLayout, scope modelDeploymentRuntimeCacheScope, subDir string) string {
	base := ModelDeploymentCompileCacheMountPath
	switch scope {
	case modelDeploymentRuntimeCacheScopeJIT:
		base = layout.jitMountPath()
	case modelDeploymentRuntimeCacheScopeCompile:
		base = layout.compileMountPath()
	}
	return path.Join(base, subDir)
}

func resolvePodCacheHostPath(t *testing.T, pod *core.Pod, envName string) string {
	t.Helper()
	volume := findVolume(pod, ModelDeploymentCompileCacheVolumeName)
	require.NotNil(t, volume)
	require.NotNil(t, volume.HostPath)
	val, found := envValue(pod, envName)
	require.True(t, found, "%s must be rendered", envName)
	require.True(t, val == ModelDeploymentCompileCacheMountPath || strings.HasPrefix(val, ModelDeploymentCompileCacheMountPath+"/"),
		"%s (%s) must sit inside %s", envName, val, ModelDeploymentCompileCacheMountPath)
	rel := strings.TrimPrefix(val, ModelDeploymentCompileCacheMountPath)
	return path.Join(volume.HostPath.Path, rel)
}

// TestModelDeploymentRuntimeCacheDefaultedEnv pins where each engine is told its startup caches
// live, both with and without an accelerated three-tier host layout.
func TestModelDeploymentRuntimeCacheDefaultedEnv(t *testing.T) {
	layouts := []struct {
		name   string
		layout modelDeploymentCompileCacheLayout
	}{
		{name: "flat layout (CPU-only or overridden mount)"},
		{
			name: "three-tier host layout",
			layout: modelDeploymentCompileCacheLayout{
				ModelSubPath:  "nvidia-sglang/m-0123456789abcdef0123456789abcdef",
				JITSubDir:     "jit/11223344",
				CompileSubDir: "tp8-pp1-dp1-ep4-cp1_1-deadbeef",
			},
		},
	}

	for _, l := range layouts {
		want := make([]core.EnvVar, 0, len(runtimeCacheEnvLayout))
		for _, c := range runtimeCacheEnvLayout {
			want = append(want, core.EnvVar{
				Name:  c.name,
				Value: expectedRuntimeCachePath(l.layout, c.scope, c.subDir),
			})
		}

		for _, engine := range []string{
			workercore.ModelDeploymentEngineVLLM, workercore.ModelDeploymentEngineSGLang,
		} {
			t.Run(engine+" "+l.name, func(t *testing.T) {
				assert.Equal(t, want, modelDeploymentRuntimeCacheDefaultedEnv(engine, l.layout))
			})
		}
	}

	t.Run("an engine the operator does not know gets nothing rather than a wrong path",
		func(t *testing.T) {
			assert.Nil(t, modelDeploymentRuntimeCacheDefaultedEnv("Triton", modelDeploymentCompileCacheLayout{}))
		})
}

// TestModelDeploymentRuntimeCacheEnvStaysInsideTheCacheMount pins the two properties that make
// the redirect work: every value is inside the mount, and no two caches share a directory, so
// one cache cannot write over another's files.
func TestModelDeploymentRuntimeCacheEnvStaysInsideTheCacheMount(t *testing.T) {
	layout := modelDeploymentCompileCacheLayout{
		ModelSubPath:  "nvidia-vllm/m-0123456789abcdef0123456789abcdef",
		JITSubDir:     "jit/11223344",
		CompileSubDir: "tp1-pp1-dp1-ep1-cp1_1-deadbeef",
	}
	env := modelDeploymentRuntimeCacheDefaultedEnv(workercore.ModelDeploymentEngineVLLM, layout)
	require.NotEmpty(t, env)

	seen := map[string]string{}
	for _, e := range env {
		assert.True(t, strings.HasPrefix(e.Value, ModelDeploymentCompileCacheMountPath+"/"),
			"%s points outside the cache mount: %s", e.Name, e.Value)
		other, shared := seen[e.Value]
		assert.False(t, shared, "%s and %s would share one directory", e.Name, other)
		seen[e.Value] = e.Name
	}
}

// TestRenderModelDeploymentPod_RuntimeCacheEnvPointsAtTheHostBackedMount checks the redirect
// where it is meant to take effect: the container's environment names a path inside the volume
// the operator mounted, so what an engine writes there is the node's disk and not the pod's.
func TestRenderModelDeploymentPod_RuntimeCacheEnvPointsAtTheHostBackedMount(t *testing.T) {
	for _, engine := range []string{
		workercore.ModelDeploymentEngineVLLM, workercore.ModelDeploymentEngineSGLang,
	} {
		t.Run(engine, func(t *testing.T) {
			md := newRenderDeployment(func(md *workercore.ModelDeployment) {
				md.Spec.Engine.Name = engine
				md.Spec.KVCache = nil
			})
			at := newRenderAcceleratorType()
			layout, err := buildModelDeploymentCompileCacheLayout(ModelDeploymentCompileCacheInput{
				Deployment:      md,
				Role:            &md.Spec.Roles[0],
				AcceleratorType: at,
			})
			require.NoError(t, err)

			pod := renderOne(t, md, at)

			volume := findVolume(pod, ModelDeploymentCompileCacheVolumeName)
			require.NotNil(t, volume, "the managed role carries the cache volume")
			require.NotNil(t, volume.HostPath)
			assert.Equal(t, path.Join(DefaultModelDeploymentCompileCacheHostDir, layout.ModelSubPath), volume.HostPath.Path)
			mount := findMount(&pod.Spec.Containers[0], ModelDeploymentCompileCacheVolumeName)
			require.NotNil(t, mount, "the cache volume is mounted into the engine's container")
			require.Equal(t, ModelDeploymentCompileCacheMountPath, mount.MountPath)

			for _, c := range runtimeCacheEnvLayout {
				value, found := envValue(pod, c.name)
				require.True(t, found, "%s is not rendered into the container", c.name)
				assert.Equal(t, expectedRuntimeCachePath(layout, c.scope, c.subDir), value)
				assert.True(t, strings.HasPrefix(value, mount.MountPath+"/"),
					"%s points outside the mounted cache: %s", c.name, value)
			}
		})
	}
}

// TestRenderModelDeploymentPod_RuntimeCacheEnvIsDefaultedNotOwned pins who decides where a
// cache lives. Defaulted is the load-bearing half: an owned name would be refused at
// admission, so a user who mounts the cache elsewhere, or who runs an image whose engine
// spells the variable differently, could not say so at all.
func TestRenderModelDeploymentPod_RuntimeCacheEnvIsDefaultedNotOwned(t *testing.T) {
	for _, c := range runtimeCacheEnvLayout {
		t.Run(c.name+" is a default, not a refusal", func(t *testing.T) {
			assert.True(t, ModelDeploymentDefaultsEnv(c.name))
			for _, engine := range []string{
				workercore.ModelDeploymentEngineVLLM, workercore.ModelDeploymentEngineSGLang,
			} {
				assert.False(t, ModelDeploymentOwnsEnv(engine, c.name),
					"%s must not be owned on %s, or a user could not redirect the cache",
					c.name, engine)
			}
		})
	}

	t.Run("a user entry replaces the default", func(t *testing.T) {
		md := newRenderDeployment(func(md *workercore.ModelDeployment) {
			md.Spec.KVCache = nil
			md.Spec.Roles[0].Env = []workercore.ModelDeploymentEnvVar{
				{Name: "TRITON_CACHE_DIR", Value: "/mnt/scratch/triton"},
			}
		})

		pod := renderOne(t, md, newRenderAcceleratorType())

		value, found := envValue(pod, "TRITON_CACHE_DIR")
		require.True(t, found)
		assert.Equal(t, "/mnt/scratch/triton", value)
	})

	t.Run("a take-over role is told nothing about a cache it does not have", func(t *testing.T) {
		md := newRenderDeployment(func(md *workercore.ModelDeployment) {
			md.Spec.KVCache = nil
			md.Spec.Roles[0].Command = []string{"/bin/my-server", "--flag"}
		})

		pod := renderOne(t, md, newRenderAcceleratorType())

		for _, c := range runtimeCacheEnvLayout {
			_, found := envValue(pod, c.name)
			assert.False(t, found, "%s must not be rendered for a take-over role", c.name)
		}
	})
}

// TestRenderModelDeploymentPod_KernelArtifactRolloutPreservesWeightsAndJITCaches guards against
// the production H200 regression where promoting or rolling back a ModelKernelArtifact invalidated
// HF_HUB_CACHE (forcing full weight re-download) and hardware/engine JIT caches (forcing full JIT
// recompilation). Compiled graph caches must stay isolated per kernel generation.
func TestRenderModelDeploymentPod_KernelArtifactRolloutPreservesWeightsAndJITCaches(t *testing.T) {
	at := newRenderAcceleratorType()
	digestGen1 := "sha256:" + strings.Repeat("1", 64)
	digestGen2 := "sha256:" + strings.Repeat("2", 64)

	weightEnvs := []string{"HF_HUB_CACHE", "HF_XET_CACHE", "PIP_CACHE_DIR", "TORCH_HOME"}
	commonJITEnvs := []string{
		"FLASHINFER_WORKSPACE_BASE", "TRITON_CACHE_DIR", "DG_JIT_CACHE_DIR",
		"TORCH_EXTENSIONS_DIR", "TVM_FFI_CACHE_DIR", "CUDA_CACHE_PATH",
		"AITER_JIT_DIR", "MIOPEN_USER_DB_PATH", "MIOPEN_CUSTOM_CACHE_DIR", "CCACHE_DIR",
	}

	for _, tc := range []struct {
		engine       string
		image        string
		graphEnvs    []string
		extraJITEnvs []string
	}{
		{
			engine:       workercore.ModelDeploymentEngineSGLang,
			image:        "lmsysorg/sglang:v1.0.1",
			graphEnvs:    []string{"SGLANG_CACHE_DIR", "TORCHINDUCTOR_CACHE_DIR"},
			extraJITEnvs: []string{"SGLANG_JIT_CACHE_DIR", "SGLANG_DG_CACHE_DIR"},
		},
		{
			engine:    workercore.ModelDeploymentEngineVLLM,
			image:     "vllm/vllm-openai:v0.19.0",
			graphEnvs: []string{"VLLM_CACHE_ROOT", "TORCHINDUCTOR_CACHE_DIR"},
		},
	} {
		t.Run(tc.engine, func(t *testing.T) {
			renderWithKernel := func(digest string) *core.Pod {
				md := newRenderDeployment(func(md *workercore.ModelDeployment) {
					md.Spec.Engine.Name = tc.engine
					md.Spec.Engine.Image = tc.image
					md.Spec.KVCache = nil
					md.Spec.Roles[0].ExtraArgs = []string{"--tp-size", "8", "--ep-size", "4"}
				})
				var kernel *ModelDeploymentKernelRender
				if digest != "" {
					kernel = &ModelDeploymentKernelRender{
						Delivery:       workercore.ModelDeploymentKernelDeliveryNode,
						ArtifactName:   "mk-canary",
						ArtifactUID:    "mka-uid",
						ManifestDigest: digest,
					}
				}
				pod, err := renderModelDeploymentPod(t.Context(), ModelDeploymentRenderInput{
					Deployment:      md,
					Role:            &md.Spec.Roles[0],
					AcceleratorType: at,
					KernelArtifact:  kernel,
				})
				require.NoError(t, err)
				return pod
			}

			stock := renderWithKernel("")
			gen1 := renderWithKernel(digestGen1)
			gen2 := renderWithKernel(digestGen2)
			rollback := renderWithKernel("")

			stockVol := findVolume(stock, ModelDeploymentCompileCacheVolumeName)
			require.NotNil(t, stockVol)
			require.NotNil(t, stockVol.HostPath)
			for _, pod := range []*core.Pod{gen1, gen2, rollback} {
				vol := findVolume(pod, ModelDeploymentCompileCacheVolumeName)
				require.NotNil(t, vol)
				require.NotNil(t, vol.HostPath)
				assert.Equal(t, stockVol.HostPath.Path, vol.HostPath.Path,
					"host volume root must stay model-scoped across kernel artifact transitions")
			}

			stableEnvs := append(append([]string(nil), weightEnvs...), commonJITEnvs...)
			stableEnvs = append(stableEnvs, tc.extraJITEnvs...)
			for _, name := range stableEnvs {
				wantHost := resolvePodCacheHostPath(t, stock, name)
				assert.Equal(t, wantHost, resolvePodCacheHostPath(t, gen1, name),
					"%s must stay at exact same host directory on canary promotion", name)
				assert.Equal(t, wantHost, resolvePodCacheHostPath(t, gen2, name),
					"%s must stay at exact same host directory on gen2 promotion", name)
				assert.Equal(t, wantHost, resolvePodCacheHostPath(t, rollback, name),
					"%s must stay at exact same host directory on rollback", name)
			}

			for _, name := range tc.graphEnvs {
				stockHost := resolvePodCacheHostPath(t, stock, name)
				gen1Host := resolvePodCacheHostPath(t, gen1, name)
				gen2Host := resolvePodCacheHostPath(t, gen2, name)
				rollbackHost := resolvePodCacheHostPath(t, rollback, name)
				assert.NotEqual(t, stockHost, gen1Host,
					"%s must isolate stock from gen1 compiled graphs", name)
				assert.NotEqual(t, gen1Host, gen2Host,
					"%s must isolate gen1 from gen2 compiled graphs", name)
				assert.Equal(t, stockHost, rollbackHost,
					"%s rollback must return to the stock compiled graph directory", name)
			}
		})
	}
}

// TestRenderModelDeploymentPod_ParallelismFlagAndImageChanges verifies that weight caches survive
// EP/TP, engine flag, and image changes, JIT caches survive EP/TP and flag changes while isolating
// engine image upgrades, and compiled graph caches isolate every compilation-affecting change.
func TestRenderModelDeploymentPod_ParallelismFlagAndImageChanges(t *testing.T) {
	at := newRenderAcceleratorType()
	render := func(image string, extraArgs ...string) *core.Pod {
		md := newRenderDeployment(func(md *workercore.ModelDeployment) {
			md.Spec.Engine.Name = workercore.ModelDeploymentEngineSGLang
			md.Spec.Engine.Image = image
			md.Spec.KVCache = nil
			md.Spec.Roles[0].Image = ""
			md.Spec.Roles[0].ExtraArgs = extraArgs
		})
		return renderOne(t, md, at)
	}

	base := render("lmsysorg/sglang:v1.0.1", "--tp-size", "8", "--ep-size", "4", "--max-model-len", "32768")
	changedEPAndFlags := render("lmsysorg/sglang:v1.0.1", "--tp-size", "8", "--ep-size", "8", "--max-model-len", "65536")
	upgradedImage := render("lmsysorg/sglang:v1.1.0", "--tp-size", "8", "--ep-size", "4", "--max-model-len", "32768")

	for _, name := range []string{"HF_HUB_CACHE", "HF_XET_CACHE", "PIP_CACHE_DIR", "TORCH_HOME"} {
		baseHost := resolvePodCacheHostPath(t, base, name)
		assert.Equal(t, baseHost, resolvePodCacheHostPath(t, changedEPAndFlags, name),
			"%s must survive EP and flag changes", name)
		assert.Equal(t, baseHost, resolvePodCacheHostPath(t, upgradedImage, name),
			"%s must survive engine image upgrades", name)
	}

	for _, name := range []string{"SGLANG_JIT_CACHE_DIR", "SGLANG_DG_CACHE_DIR", "DG_JIT_CACHE_DIR", "TRITON_CACHE_DIR", "CUDA_CACHE_PATH"} {
		baseHost := resolvePodCacheHostPath(t, base, name)
		assert.Equal(t, baseHost, resolvePodCacheHostPath(t, changedEPAndFlags, name),
			"%s must survive EP and flag changes on the same image", name)
		assert.NotEqual(t, baseHost, resolvePodCacheHostPath(t, upgradedImage, name),
			"%s must isolate across engine image upgrades", name)
	}

	for _, name := range []string{"SGLANG_CACHE_DIR", "TORCHINDUCTOR_CACHE_DIR"} {
		baseHost := resolvePodCacheHostPath(t, base, name)
		assert.NotEqual(t, baseHost, resolvePodCacheHostPath(t, changedEPAndFlags, name),
			"%s must isolate across EP and flag changes", name)
		assert.NotEqual(t, baseHost, resolvePodCacheHostPath(t, upgradedImage, name),
			"%s must isolate across engine image upgrades", name)
	}
}

// TestRenderModelDeploymentPod_HuggingFaceCacheYieldsToHFHomeAndMount verifies that defaulted
// HF_HUB_CACHE and HF_XET_CACHE are omitted whenever HF_HOME is configured (by user env or an
// Engine-delivery ModelArtifact) or a user volume covers /root/.cache/huggingface, while explicit
// user HF_HUB_CACHE/HF_XET_CACHE entries and all non-HF caches remain intact.
func TestRenderModelDeploymentPod_HuggingFaceCacheYieldsToHFHomeAndMount(t *testing.T) {
	at := newRenderAcceleratorType()

	t.Run("user HF_HOME omits defaulted HF_HUB_CACHE and HF_XET_CACHE", func(t *testing.T) {
		md := newRenderDeployment(func(md *workercore.ModelDeployment) {
			md.Spec.KVCache = nil
			md.Spec.Roles[0].Env = []workercore.ModelDeploymentEnvVar{
				{Name: "HF_HOME", Value: "/mnt/hf"},
			}
		})
		pod := renderOne(t, md, at)

		hfHome, found := envValue(pod, "HF_HOME")
		require.True(t, found)
		assert.Equal(t, "/mnt/hf", hfHome)
		_, hasHub := envValue(pod, "HF_HUB_CACHE")
		_, hasXet := envValue(pod, "HF_XET_CACHE")
		assert.False(t, hasHub, "defaulted HF_HUB_CACHE must yield when user sets HF_HOME")
		assert.False(t, hasXet, "defaulted HF_XET_CACHE must yield when user sets HF_HOME")
		_, hasPip := envValue(pod, "PIP_CACHE_DIR")
		_, hasTriton := envValue(pod, "TRITON_CACHE_DIR")
		assert.True(t, hasPip, "non-HF caches must remain defaulted")
		assert.True(t, hasTriton, "JIT caches must remain defaulted")
	})

	t.Run("user HF_HOME with explicit HF_HUB_CACHE keeps explicit value", func(t *testing.T) {
		md := newRenderDeployment(func(md *workercore.ModelDeployment) {
			md.Spec.KVCache = nil
			md.Spec.Roles[0].Env = []workercore.ModelDeploymentEnvVar{
				{Name: "HF_HOME", Value: "/mnt/hf"},
				{Name: "HF_HUB_CACHE", Value: "/mnt/custom-hub"},
			}
		})
		pod := renderOne(t, md, at)

		hub, found := envValue(pod, "HF_HUB_CACHE")
		require.True(t, found)
		assert.Equal(t, "/mnt/custom-hub", hub)
		_, hasXet := envValue(pod, "HF_XET_CACHE")
		assert.False(t, hasXet)
	})

	for _, mountPath := range []string{
		"/root/.cache/huggingface",
		"/root/.cache/huggingface/hub",
		"/root/.cache",
	} {
		t.Run("user additionalVolumes at "+mountPath+" omits defaulted HF caches", func(t *testing.T) {
			md := newRenderDeployment(func(md *workercore.ModelDeployment) {
				md.Spec.KVCache = nil
				md.Spec.Roles[0].AdditionalVolumes = []workercore.ModelDeploymentAdditionalVolume{
					{
						MountPath:             mountPath,
						PersistentVolumeClaim: &core.PersistentVolumeClaimVolumeSource{ClaimName: "hf-weights"},
					},
				}
			})
			pod := renderOne(t, md, at)

			_, hasHub := envValue(pod, "HF_HUB_CACHE")
			_, hasXet := envValue(pod, "HF_XET_CACHE")
			assert.False(t, hasHub, "defaulted HF_HUB_CACHE must yield when %s is mounted", mountPath)
			assert.False(t, hasXet, "defaulted HF_XET_CACHE must yield when %s is mounted", mountPath)
			_, hasTorch := envValue(pod, "TORCH_HOME")
			assert.True(t, hasTorch, "non-HF caches must remain defaulted")
		})
	}

	t.Run("Engine-delivery ModelArtifact sets owned HF_HOME and omits defaulted HF caches", func(t *testing.T) {
		md := newRenderDeployment(func(md *workercore.ModelDeployment) {
			md.Spec.KVCache = nil
		})
		pod, err := renderModelDeploymentPod(t.Context(), ModelDeploymentRenderInput{
			Deployment:      md,
			Role:            &md.Spec.Roles[0],
			AcceleratorType: at,
			Artifact: &ModelDeploymentArtifactRender{
				Delivery:       workercore.ModelDeploymentModelDeliveryEngine,
				Hub:            modelDeploymentHubHuggingFace,
				Repository:     "Qwen/Qwen2.5-72B-Instruct",
				Revision:       "0123456789abcdef0123456789abcdef01234567",
				ManifestDigest: "sha256:" + strings.Repeat("a", 64),
				Endpoint:       "https://huggingface.co",
				SizeBytes:      1024,
			},
		})
		require.NoError(t, err)

		hfHome, found := envValue(pod, "HF_HOME")
		require.True(t, found)
		assert.Equal(t, ModelDeploymentModelCachePath, hfHome)
		_, hasHub := envValue(pod, "HF_HUB_CACHE")
		_, hasXet := envValue(pod, "HF_XET_CACHE")
		assert.False(t, hasHub, "Engine delivery must download into its bounded HF_HOME emptyDir, not host hf-hub")
		assert.False(t, hasXet, "Engine delivery must download Xet chunks into its bounded HF_HOME emptyDir")
	})
}
