package worker

import (
	"path"
	"slices"

	core "k8s.io/api/core/v1"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
)

// The environment names an engine's startup and JIT caches honor, and the subdirectory of the
// cache mount each one owns.
//
// An engine opens several caches before it serves its first token, and each of them defaults to
// a path on the container's writable layer. The pod's ephemeral-storage limit measures that
// layer, so a cache that grows there evicts the pod that is filling it, while the same bytes on
// the host-backed cache mount do not count against the limit at all and persist across restarts.
//
// The names below are the distinct shared runtime and JIT cache roots honored across vLLM and
// SGLang (NVIDIA CUDA and AMD ROCm):
//
//   - HF_HUB_CACHE is where huggingface_hub downloads model weights and tokenizer files. It
//     is the cache that filled the container's writable layer in the recorded evictions, so it
//     is the one this table exists for.
//   - HF_XET_CACHE is where the Xet chunk cache lands. hf_xet reads it ahead of HF_HOME, so the
//     chunk cache joins the hub cache on the mount while the token stays local.
//   - PIP_CACHE_DIR is pip's download and wheel cache.
//   - TORCH_HOME is the root torch keeps its hub checkpoints and cached state under.
//   - FLASHINFER_WORKSPACE_BASE is the base FlashInfer builds its JIT workspace under. The
//     workspace holds the generated sources and the compiled kernels of the attention backend,
//     which the engine builds while it starts. FlashInfer appends its own ".cache/flashinfer"
//     to the base, so the tree lands under <mount>/flashinfer/.cache/flashinfer.
//   - TORCHINDUCTOR_CACHE_DIR is where torch keeps the kernels inductor compiles. Its default
//     is a directory under the temporary directory, which is the container's writable layer.
//   - TRITON_CACHE_DIR is where triton's compiled kernels are kept. Its default is under the
//     home directory, beside the cache root rather than inside it.
//   - DG_JIT_CACHE_DIR is where DeepGEMM stores JIT-compiled GEMM kernels (defaulting to
//     ~/.deep_gemm). SGLang overwrites it from SGLANG_DG_CACHE_DIR, which points at the same
//     deep_gemm subdirectory.
//   - TORCH_EXTENSIONS_DIR is where PyTorch C++/CUDA/HIP JIT extensions compile (defaulting to
//     ~/.cache/torch_extensions, which TORCH_HOME does not cover).
//   - TVM_FFI_CACHE_DIR is where TVM-FFI (used by FlashInfer, SGLang, and vLLM) caches compiled
//     FFI modules (defaulting to ~/.cache/tvm-ffi).
//   - CUDA_CACHE_PATH is where the NVIDIA driver caches PTX-to-SASS JIT output (defaulting to
//     ~/.nv/ComputeCache).
//   - AITER_JIT_DIR is where AMD ROCm AITER stores JIT-compiled kernels.
//   - MIOPEN_USER_DB_PATH is where AMD MIOpen stores user tuning/find databases (defaulting to
//     ~/.config/miopen).
//   - MIOPEN_CUSTOM_CACHE_DIR is where AMD MIOpen stores compiled binary kernel caches
//     (defaulting to ~/.cache/miopen).
//   - CCACHE_DIR is where ccache stores compiler objects during JIT builds (defaulting to
//     ~/.cache/ccache).
//
// THE HUB TOKEN IS DELIBERATELY NOT RELOCATED. huggingface_hub keeps its token and its datasets
// cache under HF_HOME, which follows XDG_CACHE_HOME when nothing pins it; pointing that root at
// the mount would carry a credential onto a host-backed directory every pod mounting the same
// path can read. Only byte-heavy cache subtrees are relocated, and HF_HOME stays on the
// container's own filesystem, so a token written there leaves the pod with the pod. The datasets
// cache stays local with it: a serving replica downloads weights, not datasets.
//
// NONE OF THESE IS THE ENGINE'S OWN CACHE ROOT. Engine-specific variables (VLLM_CACHE_ROOT,
// SGLANG_CACHE_DIR, SGLANG_JIT_CACHE_DIR, SGLANG_DG_CACHE_DIR) are rendered by
// modelDeploymentCompileCacheDefaultedEnv, and this table does not repeat them.
//
// NOTE: this mapping is coupled to where those libraries put their caches and to the variable
// each of them reads. If a future version of vLLM, SGLang, torch, triton, flashinfer, deep_gemm,
// tvm-ffi, aiter, miopen, or the Hugging Face library changes a default location or a variable
// name, update this table accordingly.
const (
	// modelDeploymentHFHubCacheEnv is where huggingface_hub downloads weights and tokenizers.
	modelDeploymentHFHubCacheEnv = "HF_HUB_CACHE"

	// modelDeploymentHFXetCacheEnv is where the Xet chunk cache lands; hf_xet reads it ahead
	// of HF_HOME.
	modelDeploymentHFXetCacheEnv = "HF_XET_CACHE"

	// modelDeploymentPIPCacheDirEnv is pip's download and wheel cache.
	modelDeploymentPIPCacheDirEnv = "PIP_CACHE_DIR"

	// modelDeploymentTorchHomeEnv is the root torch keeps its hub checkpoints and cached
	// state under.
	modelDeploymentTorchHomeEnv = "TORCH_HOME"

	// modelDeploymentFlashInferWorkspaceBaseEnv is the base FlashInfer builds its JIT
	// workspace under.
	modelDeploymentFlashInferWorkspaceBaseEnv = "FLASHINFER_WORKSPACE_BASE"

	// modelDeploymentTorchInductorCacheDirEnv is where torch keeps the kernels inductor
	// compiles.
	modelDeploymentTorchInductorCacheDirEnv = "TORCHINDUCTOR_CACHE_DIR"

	// modelDeploymentTritonCacheDirEnv is where triton keeps its compiled kernels.
	modelDeploymentTritonCacheDirEnv = "TRITON_CACHE_DIR"

	// modelDeploymentDGJITCacheDirEnv is where DeepGEMM stores JIT-compiled GEMM kernels.
	modelDeploymentDGJITCacheDirEnv = "DG_JIT_CACHE_DIR"

	// modelDeploymentTorchExtensionsDirEnv is where PyTorch C++/CUDA/HIP JIT extensions build.
	modelDeploymentTorchExtensionsDirEnv = "TORCH_EXTENSIONS_DIR"

	// modelDeploymentTVMFFICacheDirEnv is where TVM-FFI caches compiled modules.
	modelDeploymentTVMFFICacheDirEnv = "TVM_FFI_CACHE_DIR"

	// modelDeploymentCUDACachePathEnv is where the NVIDIA driver caches PTX-to-SASS JIT output.
	modelDeploymentCUDACachePathEnv = "CUDA_CACHE_PATH"

	// modelDeploymentAITERJITDirEnv is where AMD ROCm AITER stores JIT-compiled kernels.
	modelDeploymentAITERJITDirEnv = "AITER_JIT_DIR"

	// modelDeploymentMIOpenUserDBPathEnv is where AMD MIOpen stores user tuning databases.
	modelDeploymentMIOpenUserDBPathEnv = "MIOPEN_USER_DB_PATH"

	// modelDeploymentMIOpenCustomCacheDirEnv is where AMD MIOpen stores compiled kernel caches.
	modelDeploymentMIOpenCustomCacheDirEnv = "MIOPEN_CUSTOM_CACHE_DIR"

	// modelDeploymentCCacheDirEnv is where ccache stores compiler objects during JIT builds.
	modelDeploymentCCacheDirEnv = "CCACHE_DIR"

	// modelDeploymentDefaultHuggingFaceCachePath is the default HF_HOME path inside standard
	// root-based engine containers. When a user mounts a volume overlapping this path, defaulted
	// HF_HUB_CACHE and HF_XET_CACHE are omitted so the user's mount is honored.
	modelDeploymentDefaultHuggingFaceCachePath = "/root/.cache/huggingface"
)

// modelDeploymentRuntimeCacheScope selects which tier inside ModelDeploymentCompileCacheMountPath
// a runtime cache entry lives in.
type modelDeploymentRuntimeCacheScope uint8

const (
	// modelDeploymentRuntimeCacheScopeModel places weight and download caches directly under
	// the model-scoped mount root (/var/lib/gpustack/cache/<subDir>), surviving parallelism,
	// flag, image, and KernelManifestDigest changes.
	modelDeploymentRuntimeCacheScopeModel modelDeploymentRuntimeCacheScope = iota

	// modelDeploymentRuntimeCacheScopeJIT places hardware/engine kernel JIT caches under
	// jit/<jitHash8>/<subDir> (when an accelerated host layout is active), surviving
	// KernelManifestDigest, parallelism, and flag changes while staying isolated across image
	// or TORCH_CUDA_ARCH_LIST upgrades.
	modelDeploymentRuntimeCacheScopeJIT

	// modelDeploymentRuntimeCacheScopeCompile places compiled-graph caches under
	// <shape>-<hash8>/<subDir> (when an accelerated host layout is active), isolated by image,
	// parallelism, compilation-affecting flags/env, and KernelManifestDigest.
	modelDeploymentRuntimeCacheScopeCompile
)

// modelDeploymentRuntimeCache is one cache environment name, its subdirectory, and its tier scope.
type modelDeploymentRuntimeCache struct {
	// Name is the environment variable the library reads.
	Name string

	// SubDir is the directory under the tier's root the name is rendered to.
	SubDir string

	// Scope selects which tier inside the cache mount owns this subdirectory.
	Scope modelDeploymentRuntimeCacheScope
}

// modelDeploymentRuntimeCaches is the table of the caches an engine opens while it starts, in
// the order they are rendered. The order is fixed so that a rendered environment is the same
// document every time.
var modelDeploymentRuntimeCaches = []modelDeploymentRuntimeCache{
	{Name: modelDeploymentHFHubCacheEnv, SubDir: "hf-hub", Scope: modelDeploymentRuntimeCacheScopeModel},
	{Name: modelDeploymentHFXetCacheEnv, SubDir: "xet", Scope: modelDeploymentRuntimeCacheScopeModel},
	{Name: modelDeploymentPIPCacheDirEnv, SubDir: "pip", Scope: modelDeploymentRuntimeCacheScopeModel},
	{Name: modelDeploymentTorchHomeEnv, SubDir: "torch", Scope: modelDeploymentRuntimeCacheScopeModel},
	{Name: modelDeploymentFlashInferWorkspaceBaseEnv, SubDir: "flashinfer", Scope: modelDeploymentRuntimeCacheScopeJIT},
	{Name: modelDeploymentTorchInductorCacheDirEnv, SubDir: "inductor", Scope: modelDeploymentRuntimeCacheScopeCompile},
	{Name: modelDeploymentTritonCacheDirEnv, SubDir: "triton", Scope: modelDeploymentRuntimeCacheScopeJIT},
	{Name: modelDeploymentDGJITCacheDirEnv, SubDir: "deep_gemm", Scope: modelDeploymentRuntimeCacheScopeJIT},
	{Name: modelDeploymentTorchExtensionsDirEnv, SubDir: "torch-extensions", Scope: modelDeploymentRuntimeCacheScopeJIT},
	{Name: modelDeploymentTVMFFICacheDirEnv, SubDir: "tvm-ffi", Scope: modelDeploymentRuntimeCacheScopeJIT},
	{Name: modelDeploymentCUDACachePathEnv, SubDir: "nv", Scope: modelDeploymentRuntimeCacheScopeJIT},
	{Name: modelDeploymentAITERJITDirEnv, SubDir: "aiter", Scope: modelDeploymentRuntimeCacheScopeJIT},
	{Name: modelDeploymentMIOpenUserDBPathEnv, SubDir: "miopen/db", Scope: modelDeploymentRuntimeCacheScopeJIT},
	{Name: modelDeploymentMIOpenCustomCacheDirEnv, SubDir: "miopen/cache", Scope: modelDeploymentRuntimeCacheScopeJIT},
	{Name: modelDeploymentCCacheDirEnv, SubDir: "ccache", Scope: modelDeploymentRuntimeCacheScopeJIT},
}

// modelDeploymentRuntimeCacheEnvNames are the names of the table, for the registry that
// decides which environment variables the operator merely defaults.
var modelDeploymentRuntimeCacheEnvNames = []string{
	modelDeploymentHFHubCacheEnv,
	modelDeploymentHFXetCacheEnv,
	modelDeploymentPIPCacheDirEnv,
	modelDeploymentTorchHomeEnv,
	modelDeploymentFlashInferWorkspaceBaseEnv,
	modelDeploymentTorchInductorCacheDirEnv,
	modelDeploymentTritonCacheDirEnv,
	modelDeploymentDGJITCacheDirEnv,
	modelDeploymentTorchExtensionsDirEnv,
	modelDeploymentTVMFFICacheDirEnv,
	modelDeploymentCUDACachePathEnv,
	modelDeploymentAITERJITDirEnv,
	modelDeploymentMIOpenUserDBPathEnv,
	modelDeploymentMIOpenCustomCacheDirEnv,
	modelDeploymentCCacheDirEnv,
}

// modelDeploymentIsHuggingFaceCacheEnv reports whether name is a Hugging Face cache directory
// variable whose default takes precedence over HF_HOME and ~/.cache/huggingface.
func modelDeploymentIsHuggingFaceCacheEnv(name string) bool {
	return name == modelDeploymentHFHubCacheEnv || name == modelDeploymentHFXetCacheEnv
}

// modelDeploymentHuggingFaceCacheMountOverridden reports whether a role's additionalVolumes
// mounts a path covering the default Hugging Face cache directory (/root/.cache/huggingface).
func modelDeploymentHuggingFaceCacheMountOverridden(
	additionalVolumes []workercore.ModelDeploymentAdditionalVolume,
) bool {
	return slices.ContainsFunc(additionalVolumes, func(v workercore.ModelDeploymentAdditionalVolume) bool {
		return modelDeploymentCompileCachePathsOverlap(v.MountPath, modelDeploymentDefaultHuggingFaceCachePath)
	})
}

// modelDeploymentRuntimeCacheDefaultedEnv returns the defaulted environment entries that point
// an engine's startup caches into the mounted cache layout.
//
// IT IS A DEFAULT AND NOT AN OWNERSHIP. A role that sets one of these names keeps its own
// value: the operator claims only the default, and the volume mounted at
// ModelDeploymentCompileCacheMountPath is what makes that default true.
//
// An engine the operator does not know gets nothing rather than a wrong path. The names belong
// to the libraries an engine may or may not carry, so a name the operator cannot vouch for
// would be a claim about an engine it has never seen.
func modelDeploymentRuntimeCacheDefaultedEnv(
	engine string, layout modelDeploymentCompileCacheLayout,
) []core.EnvVar {
	switch engine {
	case workercore.ModelDeploymentEngineVLLM, workercore.ModelDeploymentEngineSGLang:
	default:
		return nil
	}

	jitRoot := layout.jitMountPath()
	compileRoot := layout.compileMountPath()

	env := make([]core.EnvVar, 0, len(modelDeploymentRuntimeCaches))
	for _, c := range modelDeploymentRuntimeCaches {
		base := ModelDeploymentCompileCacheMountPath
		switch c.Scope {
		case modelDeploymentRuntimeCacheScopeJIT:
			base = jitRoot
		case modelDeploymentRuntimeCacheScopeCompile:
			base = compileRoot
		}
		env = append(env, core.EnvVar{
			Name:  c.Name,
			Value: path.Join(base, c.SubDir),
		})
	}

	return env
}
