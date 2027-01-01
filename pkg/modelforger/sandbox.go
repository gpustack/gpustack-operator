package modelforger

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	stdjson "encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	core "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	kvalidation "k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/utils/ptr"
	kueuectrlconst "sigs.k8s.io/kueue/pkg/controller/constants"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	forgerstep "gpustack.ai/gpustack/pkg/modelforger/step"
	"gpustack.ai/gpustack/pkg/modelkernelkey"
	"gpustack.ai/gpustack/pkg/modelstore"
	"gpustack.ai/gpustack/pkg/nodefeature"
	"gpustack.ai/gpustack/pkg/utils/json"
)

const (
	// InputMountPath is where the read-only forge-input ConfigMap is mounted inside ForgeSandbox.
	InputMountPath = "/var/run/gpustack/forge/input"
	// OutputMountPath is where the forge-output emptyDir is mounted inside ForgeSandbox.
	OutputMountPath = "/var/run/gpustack/forge/output"
	// VerifiedMountPath is where the forge-verified emptyDir is mounted inside ForgeSandbox.
	VerifiedMountPath = "/var/run/gpustack/forge/verified"
	// StateMountPath is where the forge-state emptyDir is mounted inside ForgeSandbox when
	// sandbox.stateOutput is enabled.
	StateMountPath = "/var/run/gpustack/forge/state"
	// PreviousStateMountPath is where a previous generation's campaign state CSI volume is mounted
	// read-only inside forge-runner.
	PreviousStateMountPath = "/var/run/gpustack/forge/previous-state"
	// KBMountBasePath is the read-only parent directory where external knowledge packs are mounted
	// inside forge-runner at /var/run/gpustack/forge/kb/<name>.
	KBMountBasePath = "/var/run/gpustack/forge/kb"
	// StepMountPath is where the forge-step emptyDir is mounted when state-preserving step wrapping
	// is active.
	StepMountPath = "/var/run/gpustack/forge/step"
	// ToolsMountPath is where the read-only forge-tools emptyDir carrying gpustack-forge-step is
	// mounted on external forge-runner and forge-verifier containers when stateOutput is enabled.
	ToolsMountPath = "/var/run/gpustack/forge/tools"
	// EnginePluginMountPath is where the staged ForgeEnginePlugin/v1 + forgevo_verifier bundle is
	// mounted read-only.
	EnginePluginMountPath = "/var/run/gpustack/forge/plugin"
	// EnginePluginPythonPath exposes both the plugin mount root and its python/ subdirectory on
	// PYTHONPATH so forgevo_verifier, forgevo_measure, and forgevo_plugin resolve from the :ro mount.
	EnginePluginPythonPath = EnginePluginMountPath + ":" + EnginePluginMountPath + "/python"
	// BaselineMountPath is where the clean-engine forge-baseline emptyDir is mounted.
	BaselineMountPath = "/var/run/gpustack/forge/baseline"
	// BaselineFileName names the gpustack-forge-baseline/v1 JSON written by forge-baseline.
	BaselineFileName = "engine-baselines.json"
	// BaselineSchemaVersion identifies engine-baselines.json emitted by forge-baseline.
	BaselineSchemaVersion = "gpustack-forge-baseline/v1"
	// DefaultEnginePluginSourceDir is the default directory inside a runner image carrying a plugin bundle.
	DefaultEnginePluginSourceDir = "/opt/gpustack/engine-plugin"
	// TmpMountPath is the writable scratch emptyDir mount path under ReadOnlyRootFilesystem.
	TmpMountPath = "/tmp"
	// OperatorSentinelSourceDir is where the unpacked engine-sentinel package lives in the operator image.
	OperatorSentinelSourceDir = "/etc/gpustack/lib/engine-sentinel"
	// ForgeStepBinaryName names the static step-wrapper binary staged into ToolsMountPath.
	ForgeStepBinaryName = "gpustack-forge-step"
	// OperatorForgeStepSourcePath is where the static gpustack-forge-step binary lives in the operator image.
	OperatorForgeStepSourcePath = "/usr/bin/gpustack-forge-step"

	// InputVolumeName names the read-only input ConfigMap volume on ForgeSandbox.
	InputVolumeName = "forge-input"
	// OutputVolumeName names the emptyDir staging volume written by forge-runner and read by forge-verifier.
	OutputVolumeName = "forge-output"
	// VerifiedVolumeName names the emptyDir volume where forge-verifier writes verification-report.json.
	VerifiedVolumeName = "forge-verified"
	// StateVolumeName names the campaign-state emptyDir written by the runner and ingested by the
	// worker as a forgeState artifact.
	StateVolumeName = "forge-state"
	// PreviousStateVolumeName names the read-only CSI volume carrying a prior campaign-state artifact.
	PreviousStateVolumeName = "forge-previous-state"
	// KBVolumeNamePrefix prefixes read-only external knowledge pack volume names on ForgeSandbox.
	KBVolumeNamePrefix = "forge-kb-"
	// StepVolumeName names the emptyDir volume sharing step exit metadata between wrapped initContainers.
	StepVolumeName = "forge-step"
	// ToolsVolumeName names the read-only emptyDir volume staging gpustack-forge-step in External mode.
	ToolsVolumeName = "forge-tools"
	// EnginePluginVolumeName names the emptyDir volume staging the immutable forgevo runtime bundle.
	EnginePluginVolumeName = "forge-engine-plugin"
	// BaselineVolumeName names the emptyDir volume carrying clean-engine per-bucket baselines.
	BaselineVolumeName = "forge-baseline"
	// TmpVolumeName names the bounded emptyDir scratch volume mounted at /tmp.
	TmpVolumeName = "tmp"

	// ForgeSandboxMetricsPort is the TCP port exposed by forge-runner for live progress and usage scraping.
	ForgeSandboxMetricsPort int32 = 9095
	// ForgeSandboxMetricsPortName names the metrics container port on forge-runner.
	ForgeSandboxMetricsPortName = "metrics"

	// StepRunnerExitCodeFile names the file inside StepMountPath recording forge-runner's exit code.
	StepRunnerExitCodeFile = forgerstep.RunnerExitCodeFile
	// StepTerminationPrefix prefixes wrapped initContainer termination messages in /dev/termination-log.
	StepTerminationPrefix = forgerstep.TerminationPrefix
	// StepTerminationSkipped marks a wrapped step skipped because an upstream step failed.
	StepTerminationSkipped = forgerstep.TerminationSkipped
	// StepSkipReasonNoManifest is the skip reason emitted when forge-verifier is skipped because
	// forge-runner exited without writing dispatch-manifest.json.
	StepSkipReasonNoManifest = forgerstep.SkipReasonMissingFilePrefix + DispatchManifestFileName
	// StepRoleRunner identifies the forge-runner role in step-wrapper invocations.
	StepRoleRunner = forgerstep.RoleRunner
	// StepRoleVerifier identifies the forge-verifier role in step-wrapper invocations.
	StepRoleVerifier = forgerstep.RoleVerifier
	// MaxStepTerminationBytes is Kubelet's 4096-byte cap on /dev/termination-log payloads.
	MaxStepTerminationBytes = forgerstep.MaxTerminationBytes

	// RunnerContainerName names the synthesis initContainer inside ForgeSandbox.
	RunnerContainerName = "forge-runner"
	// StageToolsContainerName names the initContainer staging gpustack-forge-step when stateOutput is enabled.
	StageToolsContainerName = "forge-stage-tools"
	// StageEnginePluginContainerName names the zero-GPU initContainer staging the forgevo runtime bundle.
	StageEnginePluginContainerName = "stage-engine-plugin"
	// BaselineContainerName names the pre-runner clean-engine baseline initContainer inside ForgeSandbox.
	BaselineContainerName = "forge-baseline"
	// VerifierContainerName names the independent verification initContainer inside ForgeSandbox.
	VerifierContainerName = "forge-verifier"
	// HoldContainerName names the bounded main container holding the Pod alive during ingestion.
	HoldContainerName = "forge-hold"

	// MaxInputConfigMapBytes bounds the serialized forge-input ConfigMap size.
	MaxInputConfigMapBytes = 512 << 10
	// DefaultSandboxTimeoutSeconds is the default ActiveDeadlineSeconds for ForgeSandbox Pods (75m).
	DefaultSandboxTimeoutSeconds int64 = 4500
	// DefaultSandboxRunnerHeadroomSeconds is the maximum headroom reserved below
	// ActiveDeadlineSeconds when deriving forge-runner's soft wallTimeBudgetSeconds (30m), so
	// default 4500s (75m) yields a 2700s (45m) soft runner budget with 30m left for baseline,
	// graceful manifest flush, and forge-verifier.
	DefaultSandboxRunnerHeadroomSeconds int64 = 1800
	// DefaultHoldMaxDuration is the default maximum hold window for gpustack-operator model-forger hold.
	DefaultHoldMaxDuration = 10 * time.Minute

	// SandboxLabelName identifies ForgeSandbox Pods and ConfigMaps.
	SandboxLabelName = "app.kubernetes.io/name"
	// SandboxLabelInstance carries the owning ModelDeploymentForger name.
	SandboxLabelInstance = "app.kubernetes.io/instance"
	// SandboxLabelComponent identifies ForgeSandbox component objects.
	SandboxLabelComponent = "app.kubernetes.io/component"
	// SandboxLabelManagedBy marks ForgeSandbox resources as owned by gpustack-operator.
	SandboxLabelManagedBy = "app.kubernetes.io/managed-by"
	// SandboxLabelRole carries the targeted ModelDeployment role name.
	SandboxLabelRole = "forger.gpustack.ai/role"
	// SandboxLabelGeneration carries the 1-based forge generation number.
	SandboxLabelGeneration = "forger.gpustack.ai/generation"

	// EnvForgeInputDir names the injected input directory environment variable on forge-runner.
	EnvForgeInputDir = "GPUSTACK_FORGE_INPUT_DIR"
	// EnvForgeOutputDir names the injected output directory environment variable on forge-runner.
	EnvForgeOutputDir = "GPUSTACK_FORGE_OUTPUT_DIR"
	// EnvForgeStateDir names the injected state output directory environment variable on forge-runner.
	EnvForgeStateDir = "GPUSTACK_FORGE_STATE_DIR"
	// EnvForgePreviousStateDir names the injected previous-state directory environment variable on forge-runner.
	EnvForgePreviousStateDir = "GPUSTACK_FORGE_PREVIOUS_STATE_DIR"
	// EnvForgeEngineImage names the scalar serving engine image environment variable on forge-runner.
	EnvForgeEngineImage = "GPUSTACK_FORGE_ENGINE_IMAGE"
	// EnvForgeKBDir names the external knowledge-pack base directory environment variable on forge-runner.
	EnvForgeKBDir = "GPUSTACK_FORGE_KB_DIR"
	// EnvKernelMaxWorkspaceBytes passes the cluster per-device persistent kernel workspace cap
	// (in bytes) to forge-verifier and serving runtime launchers.
	EnvKernelMaxWorkspaceBytes = "GPUSTACK_KERNEL_MAX_WORKSPACE_BYTES"
	// EnvKernelEnableDeviceAot passes the cluster device_aot kill-switch ("1" or "0") to
	// forge-verifier and serving runtime launchers.
	EnvKernelEnableDeviceAot = "GPUSTACK_KERNEL_ENABLE_DEVICE_AOT"
	// EnvForgeOutputSizeLimitBytes passes the configured forge-output size cap in bytes to
	// forge-verifier.
	EnvForgeOutputSizeLimitBytes = "GPUSTACK_FORGE_OUTPUT_SIZE_LIMIT_BYTES"
	// EnvForgeEnginePluginDir passes the read-only staged engine plugin directory to sentinel/verifier.
	EnvForgeEnginePluginDir = "GPUSTACK_FORGE_ENGINE_PLUGIN_DIR"
	// EnvForgeEnginePluginSource optionally overrides the source plugin directory inside runner images.
	EnvForgeEnginePluginSource = "GPUSTACK_FORGE_ENGINE_PLUGIN_SOURCE"
	// EnvForgeBaselineFile passes the read-only engine-baselines.json path to forge-runner and forge-baseline.
	EnvForgeBaselineFile = "GPUSTACK_FORGE_BASELINE_FILE"
	// EnvForgeBaselineTimeoutSeconds caps the internal wall-clock budget of forge-baseline.
	EnvForgeBaselineTimeoutSeconds = "GPUSTACK_FORGE_BASELINE_TIMEOUT_SECONDS"
	// EnvForgeRequireEngineNativeBaseline requires __gpustack_baseline_source__ == "engine_native" in verifier/baseline.
	EnvForgeRequireEngineNativeBaseline = "GPUSTACK_FORGE_REQUIRE_ENGINE_NATIVE_BASELINE"

	// StageEnginePluginScript copies an optional ForgeEnginePlugin/v1 bundle from
	// GPUSTACK_FORGE_ENGINE_PLUGIN_SOURCE (default /opt/gpustack/engine-plugin) into
	// EnginePluginMountPath and exits 0 cleanly when no manifest is present.
	StageEnginePluginScript = `src="${` + EnvForgeEnginePluginSource +
		`:-` + DefaultEnginePluginSourceDir +
		`}"; if [ -f "$src/forge-engine-plugin.yaml" ]; then cp -R "$src/." ` +
		EnginePluginMountPath + `/; fi`

	// MinTmpSizeLimitBytes is the minimum allowed /tmp emptyDir size limit (2 GiB).
	MinTmpSizeLimitBytes int64 = 2 << 30
	// DefaultTmpSizeLimitBytes is the default /tmp emptyDir size limit (4 GiB).
	DefaultTmpSizeLimitBytes int64 = 4 << 30
	// MaxTmpSizeLimitBytes is the maximum allowed /tmp emptyDir size limit (32 GiB).
	MaxTmpSizeLimitBytes int64 = 32 << 30

	sandboxLabelValueName      = "model-deployment-forger"
	sandboxLabelValueComponent = "forge-sandbox"
	sandboxLabelValueManagedBy = "gpustack-operator"

	envForgeInputDir           = EnvForgeInputDir
	envForgeOutputDir          = EnvForgeOutputDir
	envForgeStateDir           = EnvForgeStateDir
	envForgePreviousStateDir   = EnvForgePreviousStateDir
	envForgeEngineImage        = EnvForgeEngineImage
	envForgeKBDir              = EnvForgeKBDir
	reservedForgeEnvPrefix     = "GPUSTACK_FORGE_"
	envEngineSentinelEnable    = "GPUSTACK_ENGINE_SENTINEL_ENABLE"
	envPythonPath              = "PYTHONPATH"
	envPythonDontWriteBytecode = "PYTHONDONTWRITEBYTECODE"
	configMapDefinitionPrefix  = "def-"
	configMapWorkloadPrefix    = "wl-"
	configMapCaptureUnitPrefix = "cu-"
)

var (
	defaultOutputSizeLimitQty      = resource.MustParse("2Gi")
	defaultStateOutputSizeLimitQty = resource.MustParse("256Mi")
	defaultTmpSizeLimitQty         = resource.MustParse("4Gi")
	verifiedSizeLimitQty           = resource.MustParse("16Mi")
	enginePluginSizeLimitQty       = resource.MustParse("32Mi")
	baselineSizeLimitQty           = resource.MustParse("16Mi")
	stepSizeLimitQty               = resource.MustParse("1Mi")
	toolsSizeLimitQty              = resource.MustParse("16Mi")
	safeConfigMapKeyCharRe         = regexp.MustCompile(`[^A-Za-z0-9._-]+`)
)

// InputConfigMapSpec holds the inputs used to render a ForgeSandbox input ConfigMap.
type InputConfigMapSpec struct {
	Forger       *workercore.ModelDeploymentForger
	Name         string
	RoleName     string
	Generation   int64
	Request      ForgeRequest
	Definitions  []Definition
	Workloads    []Workload
	CaptureUnits []json.RawMessage
}

type encodedWorkload struct {
	workload Workload
	line     []byte
	order    int
}

func shouldEvictWorkloadBefore(a, b encodedWorkload) bool {
	if a.workload.ObservedDurationUs != b.workload.ObservedDurationUs {
		return a.workload.ObservedDurationUs < b.workload.ObservedDurationUs
	}
	if a.workload.UUID != b.workload.UUID {
		return a.workload.UUID > b.workload.UUID
	}
	return a.order > b.order
}

func evictNextWorkload(workloadsByDef map[string][]encodedWorkload, wlGroupNames []string) (int, bool) {
	bestGroup := ""
	bestIdx := -1
	var best encodedWorkload
	for _, safeName := range wlGroupNames {
		group := workloadsByDef[safeName]
		if len(group) <= 1 {
			continue
		}
		for idx, cand := range group {
			if bestIdx == -1 || shouldEvictWorkloadBefore(cand, best) {
				bestGroup = safeName
				bestIdx = idx
				best = cand
			}
		}
	}
	if bestIdx == -1 {
		return 0, false
	}
	workloadsByDef[bestGroup] = slices.Delete(workloadsByDef[bestGroup], bestIdx, bestIdx+1)
	return len(best.line), true
}

// BuildInputConfigMap builds an owner-referenced ConfigMap (<= 512 KiB) carrying
// forge-request.json, definitions/<name>.json, and workloads/<name>.jsonl along with the sorted
// KeyToPath projections required to mount the nested layout into /var/run/gpustack/forge/input/.
func BuildInputConfigMap(spec InputConfigMapSpec) (*core.ConfigMap, []core.KeyToPath, error) {
	if spec.Forger == nil {
		return nil, nil, errors.New("forger must not be nil")
	}
	if strings.TrimSpace(spec.Forger.Namespace) == "" || strings.TrimSpace(spec.Forger.Name) == "" {
		return nil, nil, errors.New("forger namespace and name must not be empty")
	}
	if strings.TrimSpace(spec.Name) == "" {
		return nil, nil, errors.New("input configMap name must not be empty")
	}
	if strings.TrimSpace(spec.RoleName) == "" {
		return nil, nil, errors.New("roleName must not be empty")
	}
	if spec.Generation < 1 {
		return nil, nil, fmt.Errorf("generation %d must be >= 1", spec.Generation)
	}

	reqCopy := spec.Request
	if reqCopy.SchemaVersion == "" {
		reqCopy.SchemaVersion = ForgeRequestSchemaVersion
	}
	if err := ValidateForgeRequest(&reqCopy); err != nil {
		return nil, nil, fmt.Errorf("validate forge request: %w", err)
	}

	data := make(map[string]string, 1+len(spec.Definitions)*2+len(spec.CaptureUnits))
	items := make([]core.KeyToPath, 0, 1+len(spec.Definitions)*2+len(spec.CaptureUnits))

	reqBytes, err := marshalCompactJSON(reqCopy)
	if err != nil {
		return nil, nil, fmt.Errorf("encode %s: %w", ForgeRequestFileName, err)
	}
	data[ForgeRequestFileName] = string(reqBytes)
	items = append(items, core.KeyToPath{
		Key:  ForgeRequestFileName,
		Path: ForgeRequestFileName,
	})

	usedDefNames := make(map[string]struct{}, len(spec.Definitions))
	for i := range spec.Definitions {
		def := &spec.Definitions[i]
		if err := ValidateDefinition(def); err != nil {
			return nil, nil, fmt.Errorf("definitions[%d]: %w", i, err)
		}
		safeName := sanitizeConfigMapSegment(def.Name)
		if _, dup := usedDefNames[safeName]; dup {
			return nil, nil, fmt.Errorf("duplicate sanitized definition name %q", safeName)
		}
		usedDefNames[safeName] = struct{}{}

		defBytes, err := marshalCompactJSON(def)
		if err != nil {
			return nil, nil, fmt.Errorf("encode definition %q: %w", def.Name, err)
		}
		cmKey := configMapDefinitionPrefix + safeName + ".json"
		data[cmKey] = string(defBytes)
		items = append(items, core.KeyToPath{
			Key:  cmKey,
			Path: "definitions/" + safeName + ".json",
		})
	}

	if len(spec.CaptureUnits) > 0 {
		target := modelkernelkey.CompatibilityTarget{
			Engine:        reqCopy.Engine,
			EngineVersion: reqCopy.EngineVersion,
			Manufacturer:  reqCopy.Manufacturer,
			Arch:          reqCopy.Architecture,
		}
		usedCaptureIDs := make(map[string]struct{}, len(spec.CaptureUnits))
		for i, rawUnit := range spec.CaptureUnits {
			cuMeta, err := ValidateCaptureUnit(rawUnit, &target)
			if err != nil {
				return nil, nil, fmt.Errorf("captureUnits[%d]: %w", i, err)
			}
			safeID := sanitizeConfigMapSegment(cuMeta.CaptureID)
			if _, dup := usedCaptureIDs[safeID]; dup {
				return nil, nil, fmt.Errorf("duplicate sanitized captureUnit id %q", safeID)
			}
			usedCaptureIDs[safeID] = struct{}{}

			var compactBuf bytes.Buffer
			if err := stdjson.Compact(&compactBuf, bytes.TrimSpace(rawUnit)); err != nil {
				return nil, nil, fmt.Errorf("encode captureUnit %q: %w", cuMeta.CaptureID, err)
			}
			cmKey := configMapCaptureUnitPrefix + safeID + ".json"
			data[cmKey] = compactBuf.String()
			items = append(items, core.KeyToPath{
				Key:  cmKey,
				Path: "capture-units/" + safeID + ".json",
			})
		}
	}

	workloadsByDef := make(map[string][]encodedWorkload)
	for i := range spec.Workloads {
		wl := spec.Workloads[i]
		if err := ValidateWorkload(&wl); err != nil {
			return nil, nil, fmt.Errorf("workloads[%d]: %w", i, err)
		}
		line, err := marshalCompactJSON(wl)
		if err != nil {
			return nil, nil, fmt.Errorf("encode workload %q: %w", wl.UUID, err)
		}
		defKey := strings.TrimSpace(wl.Definition)
		if defKey == "" {
			defKey = strings.TrimSpace(wl.LocalKernelKey)
		}
		if defKey == "" {
			defKey = "default"
		}
		safeName := sanitizeConfigMapSegment(defKey)
		workloadsByDef[safeName] = append(workloadsByDef[safeName], encodedWorkload{
			workload: wl,
			line:     line,
			order:    i,
		})
	}

	totalBytes := 0
	for k, v := range data {
		totalBytes += len(k) + len(v)
	}
	wlGroupNames := slices.Sorted(maps.Keys(workloadsByDef))
	for _, safeName := range wlGroupNames {
		cmKey := configMapWorkloadPrefix + safeName + ".jsonl"
		totalBytes += len(cmKey)
		for _, entry := range workloadsByDef[safeName] {
			totalBytes += len(entry.line) + 1
		}
	}

	evictedWorkloads := 0
	for totalBytes > MaxInputConfigMapBytes {
		lineLen, ok := evictNextWorkload(workloadsByDef, wlGroupNames)
		if !ok {
			break
		}
		totalBytes -= lineLen + 1
		evictedWorkloads++
	}

	if evictedWorkloads > 0 {
		for {
			reqCopy.EvictedWorkloads = evictedWorkloads
			updatedReqBytes, err := marshalCompactJSON(reqCopy)
			if err != nil {
				return nil, nil, fmt.Errorf("encode forge request with eviction metadata: %w", err)
			}
			totalBytes += len(updatedReqBytes) - len(data[ForgeRequestFileName])
			data[ForgeRequestFileName] = string(updatedReqBytes)
			if totalBytes <= MaxInputConfigMapBytes {
				break
			}
			lineLen, ok := evictNextWorkload(workloadsByDef, wlGroupNames)
			if !ok {
				break
			}
			totalBytes -= lineLen + 1
			evictedWorkloads++
		}
	}

	// Secondary eviction under tight 512 KiB budgets: drop TrafficSnapshot spans, then
	// StageBucketRows, then unmatched BucketBaselineLatenciesUs, while keeping ModelProfile,
	// BaselineLatenciesUs, and selected CaptureUnits intact.
	reencodeRequest := func() error {
		updatedReqBytes, err := marshalCompactJSON(reqCopy)
		if err != nil {
			return fmt.Errorf("re-encode forge request after budget trimming: %w", err)
		}
		totalBytes += len(updatedReqBytes) - len(data[ForgeRequestFileName])
		data[ForgeRequestFileName] = string(updatedReqBytes)
		return nil
	}
	if totalBytes > MaxInputConfigMapBytes && reqCopy.TrafficSnapshot != nil {
		snapCopy := *reqCopy.TrafficSnapshot
		if len(snapCopy.StockSpans) > 0 {
			snapCopy.StockSpans = []ForgeTimelineSpan{}
			snapCopy.Truncated = ptr.To(true)
			reqCopy.TrafficSnapshot = &snapCopy
			if err := reencodeRequest(); err != nil {
				return nil, nil, err
			}
		}
		if totalBytes > MaxInputConfigMapBytes && len(snapCopy.StageBucketRows) > 0 {
			snapCopy.StageBucketRows = []ForgeStageBucketRow{}
			snapCopy.Truncated = ptr.To(true)
			reqCopy.TrafficSnapshot = &snapCopy
			if err := reencodeRequest(); err != nil {
				return nil, nil, err
			}
		}
	}
	if totalBytes > MaxInputConfigMapBytes && len(reqCopy.BucketBaselineLatenciesUs) > 0 {
		defNameToKey := make(map[string]string, len(spec.Definitions))
		for i := range spec.Definitions {
			if name := strings.TrimSpace(spec.Definitions[i].Name); name != "" {
				if key := strings.TrimSpace(spec.Definitions[i].LocalKernelKey); key != "" {
					defNameToKey[name] = key
				}
			}
		}
		retainedBuckets := make(map[string]map[string]struct{})
		for _, safeName := range wlGroupNames {
			for _, entry := range workloadsByDef[safeName] {
				k := strings.TrimSpace(entry.workload.LocalKernelKey)
				if k == "" {
					k = defNameToKey[strings.TrimSpace(entry.workload.Definition)]
				}
				if k == "" {
					continue
				}
				if retainedBuckets[k] == nil {
					retainedBuckets[k] = make(map[string]struct{})
				}
				retainedBuckets[k][CanonicalBucketKey(entry.workload.Axes)] = struct{}{}
			}
		}
		pruned := make(map[string]map[string]float64, len(reqCopy.BucketBaselineLatenciesUs))
		for k, bmap := range reqCopy.BucketBaselineLatenciesUs {
			kept := retainedBuckets[k]
			for bkey, lat := range bmap {
				if _, ok := kept[bkey]; ok {
					if pruned[k] == nil {
						pruned[k] = make(map[string]float64)
					}
					pruned[k][bkey] = lat
				}
			}
		}
		reqCopy.BucketBaselineLatenciesUs = pruned
		if err := reencodeRequest(); err != nil {
			return nil, nil, err
		}
	}

	for _, safeName := range wlGroupNames {
		var buf bytes.Buffer
		for _, entry := range workloadsByDef[safeName] {
			buf.Write(entry.line)
			buf.WriteByte('\n')
		}
		cmKey := configMapWorkloadPrefix + safeName + ".jsonl"
		data[cmKey] = buf.String()
		items = append(items, core.KeyToPath{
			Key:  cmKey,
			Path: "workloads/" + safeName + ".jsonl",
		})
	}

	if totalBytes > MaxInputConfigMapBytes {
		return nil, nil, fmt.Errorf("input configMap size %d bytes exceeds %d byte cap",
			totalBytes, MaxInputConfigMapBytes)
	}

	slices.SortFunc(items, func(a, b core.KeyToPath) int {
		return strings.Compare(a.Key, b.Key)
	})

	cm := &core.ConfigMap{
		ObjectMeta: meta.ObjectMeta{
			Name:            spec.Name,
			Namespace:       spec.Forger.Namespace,
			Labels:          sandboxCommonLabels(spec.Forger.Name, spec.RoleName, spec.Generation),
			OwnerReferences: []meta.OwnerReference{forgerControllerOwnerRef(spec.Forger)},
		},
		Immutable: ptr.To(true),
		Data:      data,
	}
	return cm, items, nil
}

// ConfigMapVolumeItems reconstructs sorted KeyToPath projections from a ForgeSandbox input ConfigMap.
func ConfigMapVolumeItems(cm *core.ConfigMap) []core.KeyToPath {
	if cm == nil || len(cm.Data) == 0 {
		return nil
	}
	keys := slices.Sorted(maps.Keys(cm.Data))
	items := make([]core.KeyToPath, 0, len(keys))
	for _, key := range keys {
		relPath := key
		switch {
		case strings.HasPrefix(key, configMapDefinitionPrefix):
			relPath = "definitions/" + strings.TrimPrefix(key, configMapDefinitionPrefix)
		case strings.HasPrefix(key, configMapWorkloadPrefix):
			relPath = "workloads/" + strings.TrimPrefix(key, configMapWorkloadPrefix)
		case strings.HasPrefix(key, configMapCaptureUnitPrefix):
			relPath = "capture-units/" + strings.TrimPrefix(key, configMapCaptureUnitPrefix)
		}
		items = append(items, core.KeyToPath{Key: key, Path: relPath})
	}
	return items
}

// SandboxKnowledgePackMount describes one resolved read-only knowledge pack volume mounted into
// initContainer: forge-runner at /var/run/gpustack/forge/kb/<Name>.
type SandboxKnowledgePackMount struct {
	Name         string
	VolumeSource core.VolumeSource
}

// MaxKnowledgePackNameLen caps knowledgePack names so KBVolumeNamePrefix + name never exceeds the
// 63-character DNS-1123 Pod volume name limit without truncation collisions.
const MaxKnowledgePackNameLen = kvalidation.DNS1123LabelMaxLength - len(KBVolumeNamePrefix)

// KBVolumeName returns the deterministic Pod volume name for a knowledge pack DNS-1123 label.
func KBVolumeName(packName string) string {
	return SafeLabelValue(KBVolumeNamePrefix + strings.TrimSpace(packName))
}

// SandboxPodSpec holds the inputs used to build a Kueue-admitted PSA-baseline hardened ForgeSandbox Pod.
type SandboxPodSpec struct {
	Forger                  *workercore.ModelDeploymentForger
	Name                    string
	RoleName                string
	Generation              int64
	InputConfigMapName      string
	InputConfigMapItems     []core.KeyToPath
	EntranceQueue           string
	AcceleratorType         *workercore.InstanceType
	Manufacturer            string
	RuntimeClassName        string
	AcceleratorResourceName core.ResourceName
	Hardware                modelkernelkey.NodeHardware
	ExtraNodeSelector       map[string]string
	OperatorImage           string
	EngineImage             string
	// EngineImageDigest optionally carries a resolved sha256:<64 hex> image digest for a tag-only
	// EngineImage. When set, forge-runner receives EngineImage@EngineImageDigest in
	// GPUSTACK_FORGE_ENGINE_IMAGE while forge-verifier keeps the pullable EngineImage as-is.
	EngineImageDigest        string
	SandboxSpec              workercore.ModelDeploymentForgerSandboxSpec
	KnowledgePackMounts      []SandboxKnowledgePackMount
	Thresholds               *VerificationThresholds
	HoldMaxDuration          time.Duration
	ImagePullSecrets         []core.LocalObjectReference
	EnableDeviceAotArtifacts *bool
	MaxKernelWorkspaceBytes  *int64
	EnableEnginePlugin       *bool
}

// EnginePluginVolume returns the bounded 32 MiB emptyDir volume used to stage a ForgeEnginePlugin/v1 bundle.
func EnginePluginVolume() core.Volume {
	return core.Volume{
		Name: EnginePluginVolumeName,
		VolumeSource: core.VolumeSource{
			EmptyDir: &core.EmptyDirVolumeSource{
				SizeLimit: ptr.To(enginePluginSizeLimitQty.DeepCopy()),
			},
		},
	}
}

// EnginePluginVolumeMountReadOnly returns the read-only VolumeMount consumed by forge-verifier or serving Pods.
func EnginePluginVolumeMountReadOnly() core.VolumeMount {
	return core.VolumeMount{
		Name:      EnginePluginVolumeName,
		MountPath: EnginePluginMountPath,
		ReadOnly:  true,
	}
}

// BuildStageEnginePluginInitContainer returns the zero-GPU, PSA-baseline hardened initContainer
// that copies an optional ForgeEnginePlugin/v1 bundle from image into EnginePluginMountPath.
func BuildStageEnginePluginInitContainer(image string, pullPolicy core.PullPolicy) core.Container {
	return core.Container{
		Name:            StageEnginePluginContainerName,
		Image:           strings.TrimSpace(image),
		ImagePullPolicy: pullPolicy,
		Command:         []string{"/bin/sh", "-c", StageEnginePluginScript},
		SecurityContext: sandboxContainerSecurityContext(),
		VolumeMounts: []core.VolumeMount{
			{Name: EnginePluginVolumeName, MountPath: EnginePluginMountPath},
		},
	}
}

// BuildSandboxPod builds a Kueue-admitted, PSA-baseline hardened ForgeSandbox Pod with
// ReadOnlyRootFilesystem, dropped Linux capabilities, RuntimeDefault seccomp, a single accelerator
// card, slice, or hardware partition, GPU architecture nodeSelector, bounded emptyDir staging
// volumes, and zero hostPath volumes.
func BuildSandboxPod(spec SandboxPodSpec) (*core.Pod, error) {
	if spec.Forger == nil {
		return nil, errors.New("forger must not be nil")
	}
	if strings.TrimSpace(spec.Forger.Namespace) == "" || strings.TrimSpace(spec.Forger.Name) == "" {
		return nil, errors.New("forger namespace and name must not be empty")
	}
	if strings.TrimSpace(spec.Name) == "" {
		return nil, errors.New("sandbox pod name must not be empty")
	}
	if strings.TrimSpace(spec.RoleName) == "" {
		return nil, errors.New("roleName must not be empty")
	}
	if spec.Generation < 1 {
		return nil, fmt.Errorf("generation %d must be >= 1", spec.Generation)
	}
	if strings.TrimSpace(spec.InputConfigMapName) == "" {
		return nil, errors.New("inputConfigMapName must not be empty")
	}
	entrance := strings.TrimSpace(spec.EntranceQueue)
	if entrance == "" {
		return nil, errors.New("entranceQueue is required for Kueue admission")
	}
	operatorImage := strings.TrimSpace(spec.OperatorImage)
	if operatorImage == "" {
		return nil, errors.New("operatorImage must not be empty")
	}

	runnerMode := spec.SandboxSpec.RunnerMode
	if runnerMode == "" {
		runnerMode = workercore.ModelDeploymentForgerRunnerModeExternal
	}
	switch runnerMode {
	case workercore.ModelDeploymentForgerRunnerModeMock:
		if spec.SandboxSpec.Runner != nil {
			return nil, errors.New("sandbox.runner must not be set when runnerMode is Mock")
		}
	case workercore.ModelDeploymentForgerRunnerModeExternal:
		if spec.SandboxSpec.Runner == nil || strings.TrimSpace(spec.SandboxSpec.Runner.Image) == "" {
			return nil, errors.New("sandbox.runner.image is required when runnerMode is External")
		}
		if strings.TrimSpace(spec.EngineImage) == "" {
			return nil, errors.New("engineImage is required for forge-verifier when runnerMode is External")
		}
	default:
		return nil, fmt.Errorf("unsupported runnerMode %q", runnerMode)
	}

	deadlineSeconds := DefaultSandboxTimeoutSeconds
	if spec.SandboxSpec.ActiveDeadlineSeconds > 0 {
		deadlineSeconds = spec.SandboxSpec.ActiveDeadlineSeconds
	}
	outputLimit := defaultOutputSizeLimitQty.DeepCopy()
	if spec.SandboxSpec.OutputSizeLimit != nil && spec.SandboxSpec.OutputSizeLimit.Sign() > 0 {
		outputLimit = spec.SandboxSpec.OutputSizeLimit.DeepCopy()
	}
	tmpLimit := defaultTmpSizeLimitQty.DeepCopy()
	if spec.SandboxSpec.TmpSizeLimit != nil {
		limitBytes := spec.SandboxSpec.TmpSizeLimit.Value()
		if limitBytes < MinTmpSizeLimitBytes || limitBytes > MaxTmpSizeLimitBytes {
			return nil, fmt.Errorf("sandbox.tmpSizeLimit %s must be between 2Gi and 32Gi", spec.SandboxSpec.TmpSizeLimit.String())
		}
		tmpLimit = spec.SandboxSpec.TmpSizeLimit.DeepCopy()
	}
	enableDeviceAot := true
	if spec.EnableDeviceAotArtifacts != nil {
		enableDeviceAot = *spec.EnableDeviceAotArtifacts
	}
	enableEnginePlugin := true
	if spec.EnableEnginePlugin != nil {
		enableEnginePlugin = *spec.EnableEnginePlugin
	}
	maxWorkspaceBytes := DefaultMaxKernelWorkspaceBytes
	if spec.MaxKernelWorkspaceBytes != nil {
		if *spec.MaxKernelWorkspaceBytes < 0 {
			return nil, fmt.Errorf("maxKernelWorkspaceBytes %d must not be negative", *spec.MaxKernelWorkspaceBytes)
		}
		maxWorkspaceBytes = *spec.MaxKernelWorkspaceBytes
	}
	stateOutput := spec.SandboxSpec.StateOutput
	stateEnabled := stateOutput != nil && stateOutput.Enabled
	stateLimit := defaultStateOutputSizeLimitQty.DeepCopy()
	if stateEnabled && stateOutput.SizeLimit != nil && stateOutput.SizeLimit.Sign() > 0 {
		stateLimit = stateOutput.SizeLimit.DeepCopy()
	}
	holdDuration := spec.HoldMaxDuration
	if holdDuration <= 0 {
		holdDuration = DefaultHoldMaxDuration
	}

	if spec.Thresholds != nil {
		if err := ValidateThresholds(*spec.Thresholds); err != nil {
			return nil, fmt.Errorf("invalid verification thresholds: %w", err)
		}
	}

	nodeSelector := make(map[string]string, len(spec.Hardware.SelectorLabels)+len(spec.ExtraNodeSelector))
	maps.Copy(nodeSelector, spec.ExtraNodeSelector)
	maps.Copy(nodeSelector, spec.Hardware.SelectorLabels)
	if len(nodeSelector) == 0 {
		return nil, errors.New("hardware selector labels are required to pin ForgeSandbox to the probed GPU architecture")
	}

	gpuResources, err := buildSandboxContainerResources(spec)
	if err != nil {
		return nil, err
	}
	reportPath := path.Join(VerifiedMountPath, VerificationReportFileName)

	kbMounts, err := resolveSandboxKnowledgePackMounts(spec.SandboxSpec.KnowledgePacks, spec.KnowledgePackMounts)
	if err != nil {
		return nil, err
	}
	kbDirValue := ""
	if len(kbMounts) > 0 {
		kbDirValue = KBMountBasePath
	}
	engineImageValue := strings.TrimSpace(spec.EngineImage)
	runnerEngineImageValue := engineImageValue
	if engineImageValue != "" && !strings.Contains(engineImageValue, "@") {
		if d := strings.TrimSpace(spec.EngineImageDigest); ValidateSHA256Digest(d) == nil {
			runnerEngineImageValue = engineImageValue + "@" + d
		}
	}

	volumes := []core.Volume{
		{
			Name: InputVolumeName,
			VolumeSource: core.VolumeSource{
				ConfigMap: &core.ConfigMapVolumeSource{
					LocalObjectReference: core.LocalObjectReference{Name: spec.InputConfigMapName},
					Items:                slices.Clone(spec.InputConfigMapItems),
				},
			},
		},
		{
			Name: OutputVolumeName,
			VolumeSource: core.VolumeSource{
				EmptyDir: &core.EmptyDirVolumeSource{
					SizeLimit: &outputLimit,
				},
			},
		},
		{
			Name: VerifiedVolumeName,
			VolumeSource: core.VolumeSource{
				EmptyDir: &core.EmptyDirVolumeSource{
					SizeLimit: ptr.To(verifiedSizeLimitQty.DeepCopy()),
				},
			},
		},
		{
			Name: TmpVolumeName,
			VolumeSource: core.VolumeSource{
				EmptyDir: &core.EmptyDirVolumeSource{
					SizeLimit: &tmpLimit,
				},
			},
		},
	}
	if stateEnabled {
		volumes = append(volumes,
			core.Volume{
				Name: StateVolumeName,
				VolumeSource: core.VolumeSource{
					EmptyDir: &core.EmptyDirVolumeSource{
						SizeLimit: &stateLimit,
					},
				},
			},
			core.Volume{
				Name: StepVolumeName,
				VolumeSource: core.VolumeSource{
					EmptyDir: &core.EmptyDirVolumeSource{
						SizeLimit: ptr.To(stepSizeLimitQty.DeepCopy()),
					},
				},
			},
		)
	}
	for _, kb := range kbMounts {
		volumes = append(volumes, core.Volume{
			Name:         KBVolumeName(kb.Name),
			VolumeSource: kb.VolumeSource,
		})
	}

	var initContainers []core.Container
	if runnerMode == workercore.ModelDeploymentForgerRunnerModeMock {
		mockRunnerCommand := []string{"gpustack-operator"}
		mockRunnerArgs := []string{"model-forger", "mock", "--input-dir", InputMountPath, "--output-dir", OutputMountPath}
		mockVerifierCommand := []string{"gpustack-operator"}
		mockVerifierArgs := append([]string{"model-forger", "verify"}, verifierArgs(reportPath, spec.Thresholds)...)
		mockVerifierArgs = append(mockVerifierArgs,
			"--output-size-limit-bytes", strconv.FormatInt(outputLimit.Value(), 10),
			"--max-kernel-workspace-bytes", strconv.FormatInt(maxWorkspaceBytes, 10),
			"--enable-device-aot-artifacts="+strconv.FormatBool(enableDeviceAot),
		)
		if stateEnabled {
			mockRunnerCommand = []string{
				OperatorForgeStepSourcePath,
				"--role", StepRoleRunner,
				"--step-dir", StepMountPath,
				"--",
			}
			mockRunnerArgs = append([]string{"gpustack-operator"}, mockRunnerArgs...)
			mockVerifierCommand = []string{
				OperatorForgeStepSourcePath,
				"--role", StepRoleVerifier,
				"--step-dir", StepMountPath,
				"--skip-if-runner-failed",
				"--skip-if-missing", path.Join(OutputMountPath, DispatchManifestFileName),
				"--",
			}
			mockVerifierArgs = append([]string{"gpustack-operator"}, mockVerifierArgs...)
		}
		mockRunner := core.Container{
			Name: RunnerContainerName,
			// FallbackToLogsOnError keeps a reason in the termination message even when the
			// runner never wrote the termination log.
			TerminationMessagePolicy: core.TerminationMessageFallbackToLogsOnError,
			Image:                    operatorImage,
			Command:                  mockRunnerCommand,
			Args:                     mockRunnerArgs,
			Ports: []core.ContainerPort{
				{
					Name:          ForgeSandboxMetricsPortName,
					ContainerPort: ForgeSandboxMetricsPort,
					Protocol:      core.ProtocolTCP,
				},
			},
			Env:             mockRunnerEnvVars(stateOutput, runnerEngineImageValue, kbDirValue),
			Resources:       *gpuResources.DeepCopy(),
			SecurityContext: sandboxContainerSecurityContext(),
			VolumeMounts:    runnerVolumeMounts(stateEnabled, false, kbMounts),
		}
		initContainers = []core.Container{
			mockRunner,
			{
				Name:                     VerifierContainerName,
				TerminationMessagePolicy: core.TerminationMessageFallbackToLogsOnError,
				Image:                    operatorImage,
				Command:                  mockVerifierCommand,
				Args:                     mockVerifierArgs,
				Resources:                *gpuResources.DeepCopy(),
				SecurityContext:          sandboxContainerSecurityContext(),
				// Mock mode runs the built-in Go verifier and intentionally omits
				// stage-engine-plugin and forge-baseline regardless of EnableEnginePlugin.
				VolumeMounts: verifierVolumeMounts(stateEnabled, false, false),
			},
		}
	} else {
		if stateEnabled {
			volumes = append(volumes, core.Volume{
				Name: ToolsVolumeName,
				VolumeSource: core.VolumeSource{
					EmptyDir: &core.EmptyDirVolumeSource{
						SizeLimit: ptr.To(toolsSizeLimitQty.DeepCopy()),
					},
				},
			})
		}
		if enableEnginePlugin {
			volumes = append(volumes,
				EnginePluginVolume(),
				core.Volume{
					Name: BaselineVolumeName,
					VolumeSource: core.VolumeSource{
						EmptyDir: &core.EmptyDirVolumeSource{
							SizeLimit: ptr.To(baselineSizeLimitQty.DeepCopy()),
						},
					},
				},
			)
		}
		baselineFilePath := path.Join(BaselineMountPath, BaselineFileName)
		forgeStepPath := path.Join(ToolsMountPath, ForgeStepBinaryName)
		runner := spec.SandboxSpec.Runner
		runnerEnv := buildSandboxRunnerEnv(runner.Env, stateOutput, runnerEngineImageValue, kbDirValue)
		if enableEnginePlugin {
			runnerEnv = append(runnerEnv, core.EnvVar{
				Name:  EnvForgeBaselineFile,
				Value: baselineFilePath,
			})
		}
		runnerMounts := runnerVolumeMounts(stateEnabled, stateEnabled, kbMounts)
		if enableEnginePlugin {
			runnerMounts = append(runnerMounts,
				EnginePluginVolumeMountReadOnly(),
				core.VolumeMount{
					Name:      BaselineVolumeName,
					MountPath: BaselineMountPath,
					ReadOnly:  true,
				},
			)
		}
		runnerContainer := core.Container{
			Name: RunnerContainerName,
			// FallbackToLogsOnError keeps a reason in the termination message even when the
			// runner never wrote the termination log.
			TerminationMessagePolicy: core.TerminationMessageFallbackToLogsOnError,
			Image:                    strings.TrimSpace(runner.Image),
			ImagePullPolicy:          runner.ImagePullPolicy,
			Ports: []core.ContainerPort{
				{
					Name:          ForgeSandboxMetricsPortName,
					ContainerPort: ForgeSandboxMetricsPort,
					Protocol:      core.ProtocolTCP,
				},
			},
			Env:             runnerEnv,
			Resources:       *gpuResources.DeepCopy(),
			SecurityContext: sandboxContainerSecurityContext(),
			VolumeMounts:    runnerMounts,
		}
		if stateEnabled {
			runnerContainer.Command = []string{
				forgeStepPath,
				"--role", StepRoleRunner,
				"--step-dir", StepMountPath,
				"--",
			}
			if n := len(runner.Command) + len(runner.Args); n > 0 {
				mergedArgs := make([]string, 0, n)
				mergedArgs = append(mergedArgs, runner.Command...)
				mergedArgs = append(mergedArgs, runner.Args...)
				runnerContainer.Args = mergedArgs
			}
		} else {
			if len(runner.Command) > 0 {
				runnerContainer.Command = slices.Clone(runner.Command)
			}
			if len(runner.Args) > 0 {
				runnerContainer.Args = slices.Clone(runner.Args)
			}
		}
		if len(runner.EnvFrom) > 0 {
			runnerContainer.EnvFrom = make([]core.EnvFromSource, len(runner.EnvFrom))
			for i := range runner.EnvFrom {
				runner.EnvFrom[i].DeepCopyInto(&runnerContainer.EnvFrom[i])
			}
		}

		var extVerifierCommand, extVerifierArgs []string
		if enableEnginePlugin {
			extVerifierCommand = []string{"python3", "-m", "forgevo_verifier", "verify"}
			extVerifierArgs = verifierArgs(reportPath, spec.Thresholds)
		} else {
			// When forger-enable-engine-plugin is disabled in External mode, stage-engine-plugin
			// is omitted; fail closed explicitly with ENGINE_PLUGIN_REQUIRED instead of failing
			// with an opaque ModuleNotFoundError on forgevo_verifier.
			extVerifierCommand = []string{
				"python3",
				"-c",
				`import sys; sys.stderr.write("ENGINE_PLUGIN_REQUIRED: forger-enable-engine-plugin is disabled; stage-engine-plugin omitted\n"); sys.exit(1)`,
			}
		}
		if stateEnabled {
			wrappedArgs := make([]string, 0, len(extVerifierCommand)+len(extVerifierArgs))
			wrappedArgs = append(wrappedArgs, extVerifierCommand...)
			wrappedArgs = append(wrappedArgs, extVerifierArgs...)
			stepCmd := []string{
				forgeStepPath,
				"--role", StepRoleVerifier,
				"--step-dir", StepMountPath,
			}
			// Only pass skip flags when the engine plugin is enabled; when disabled, always run the
			// fail-closed ENGINE_PLUGIN_REQUIRED command so the verifier termination log surfaces
			// the explicit error instead of being preempted as skipped.
			if enableEnginePlugin {
				stepCmd = append(stepCmd,
					"--skip-if-runner-failed",
					"--skip-if-missing", path.Join(OutputMountPath, DispatchManifestFileName),
				)
			}
			stepCmd = append(stepCmd, "--")
			extVerifierCommand = stepCmd
			extVerifierArgs = wrappedArgs
		}

		enableDeviceAotEnv := "1"
		if !enableDeviceAot {
			enableDeviceAotEnv = "0"
		}
		verifierEnv := []core.EnvVar{
			{Name: envPythonPath, Value: EnginePluginPythonPath},
			{Name: envPythonDontWriteBytecode, Value: "1"},
			{Name: envEngineSentinelEnable, Value: "0"},
			{Name: EnvKernelMaxWorkspaceBytes, Value: strconv.FormatInt(maxWorkspaceBytes, 10)},
			{Name: EnvKernelEnableDeviceAot, Value: enableDeviceAotEnv},
			{Name: EnvForgeOutputSizeLimitBytes, Value: strconv.FormatInt(outputLimit.Value(), 10)},
			{Name: "HOME", Value: "/tmp"},
			{Name: "TMPDIR", Value: "/tmp"},
			{Name: "TRITON_CACHE_DIR", Value: "/tmp/triton"},
			{Name: "TORCHINDUCTOR_CACHE_DIR", Value: "/tmp/inductor"},
			{Name: "XDG_CACHE_HOME", Value: "/tmp/cache"},
		}
		if enableEnginePlugin {
			verifierEnv = append(verifierEnv,
				core.EnvVar{
					Name:  EnvForgeEnginePluginDir,
					Value: EnginePluginMountPath,
				},
				core.EnvVar{
					Name:  EnvForgeRequireEngineNativeBaseline,
					Value: "1",
				},
			)
		}
		resolvedManu, manuErr := resolveSandboxManufacturer(spec)
		if manuErr != nil {
			return nil, manuErr
		}
		isAMD := strings.EqualFold(resolvedManu, "amd")
		if isAMD {
			verifierEnv = append(verifierEnv, rocmBenchmarkNoInterceptEnvVars...)
		}
		var stageToolsContainer *core.Container
		if stateEnabled {
			stageToolsContainer = &core.Container{
				Name:            StageToolsContainerName,
				Image:           operatorImage,
				Command:         []string{"install", "-m", "0755", OperatorForgeStepSourcePath, forgeStepPath},
				SecurityContext: sandboxContainerSecurityContext(),
				VolumeMounts: []core.VolumeMount{
					{Name: ToolsVolumeName, MountPath: ToolsMountPath},
				},
			}
		}
		verifierContainer := core.Container{
			Name:                     VerifierContainerName,
			TerminationMessagePolicy: core.TerminationMessageFallbackToLogsOnError,
			Image:                    strings.TrimSpace(spec.EngineImage),
			Command:                  extVerifierCommand,
			Args:                     extVerifierArgs,
			Env:                      verifierEnv,
			Resources:                *gpuResources.DeepCopy(),
			SecurityContext:          sandboxContainerSecurityContext(),
			// forge-verifier intentionally NEVER mounts forge-baseline; it always re-measures stock latency independently.
			VolumeMounts: verifierVolumeMounts(stateEnabled, enableEnginePlugin, stateEnabled),
		}
		if stageToolsContainer != nil {
			initContainers = append(initContainers, *stageToolsContainer)
		}
		if enableEnginePlugin {
			baselineTimeoutSec := min(int64(180), max(int64(30), deadlineSeconds/10))
			baselineEnv := []core.EnvVar{
				{Name: envPythonPath, Value: EnginePluginPythonPath},
				{Name: envPythonDontWriteBytecode, Value: "1"},
				{Name: envEngineSentinelEnable, Value: "0"},
				{Name: EnvForgeEnginePluginDir, Value: EnginePluginMountPath},
				{Name: EnvForgeInputDir, Value: InputMountPath},
				{Name: EnvForgeBaselineFile, Value: baselineFilePath},
				{Name: EnvForgeBaselineTimeoutSeconds, Value: strconv.FormatInt(baselineTimeoutSec, 10)},
				{Name: EnvForgeRequireEngineNativeBaseline, Value: "1"},
				{Name: "HOME", Value: "/tmp"},
				{Name: "TMPDIR", Value: "/tmp"},
				{Name: "TRITON_CACHE_DIR", Value: "/tmp/forge-baseline-triton"},
				{Name: "TORCHINDUCTOR_CACHE_DIR", Value: "/tmp/forge-baseline-inductor"},
				{Name: "XDG_CACHE_HOME", Value: "/tmp/forge-baseline-cache"},
			}
			if isAMD {
				baselineEnv = append(baselineEnv, rocmBenchmarkNoInterceptEnvVars...)
			}
			baselineContainer := core.Container{
				Name:                     BaselineContainerName,
				TerminationMessagePolicy: core.TerminationMessageFallbackToLogsOnError,
				Image:                    strings.TrimSpace(spec.EngineImage),
				Command:                  []string{"python3", "-m", "forgevo_verifier", "baseline"},
				Args: []string{
					"--input-dir", InputMountPath,
					"--output-path", baselineFilePath,
					"--timeout-seconds", strconv.FormatInt(baselineTimeoutSec, 10),
				},
				Env:             baselineEnv,
				Resources:       *gpuResources.DeepCopy(),
				SecurityContext: sandboxContainerSecurityContext(),
				VolumeMounts: []core.VolumeMount{
					{Name: InputVolumeName, MountPath: InputMountPath, ReadOnly: true},
					EnginePluginVolumeMountReadOnly(),
					{Name: BaselineVolumeName, MountPath: BaselineMountPath},
					{Name: TmpVolumeName, MountPath: TmpMountPath},
				},
			}
			initContainers = append(initContainers,
				BuildStageEnginePluginInitContainer(runner.Image, runner.ImagePullPolicy),
				baselineContainer,
				runnerContainer,
				verifierContainer,
			)
		} else {
			initContainers = append(initContainers,
				runnerContainer,
				verifierContainer,
			)
		}
	}

	holdContainer := core.Container{
		Name:            HoldContainerName,
		Image:           operatorImage,
		Command:         []string{"gpustack-operator"},
		Args:            []string{"model-forger", "hold", "--max-duration", holdDuration.String()},
		SecurityContext: sandboxContainerSecurityContext(),
		VolumeMounts: []core.VolumeMount{
			{Name: TmpVolumeName, MountPath: TmpMountPath},
		},
	}

	labels := sandboxCommonLabels(spec.Forger.Name, spec.RoleName, spec.Generation)
	labels[kueuectrlconst.QueueLabel] = entrance

	pod := &core.Pod{
		ObjectMeta: meta.ObjectMeta{
			Name:            spec.Name,
			Namespace:       spec.Forger.Namespace,
			Labels:          labels,
			OwnerReferences: []meta.OwnerReference{forgerControllerOwnerRef(spec.Forger)},
		},
		Spec: core.PodSpec{
			RestartPolicy:                core.RestartPolicyNever,
			ActiveDeadlineSeconds:        ptr.To(deadlineSeconds),
			AutomountServiceAccountToken: ptr.To(false),
			PriorityClassName:            strings.TrimSpace(spec.SandboxSpec.PriorityClassName),
			NodeSelector:                 nodeSelector,
			ImagePullSecrets:             mergeImagePullSecrets(spec.ImagePullSecrets, spec.SandboxSpec.ImagePullSecrets),
			SecurityContext:              sandboxPodSecurityContext(),
			InitContainers:               initContainers,
			Containers:                   []core.Container{holdContainer},
			Volumes:                      volumes,
		},
	}
	if rcName := strings.TrimSpace(spec.RuntimeClassName); rcName != "" {
		pod.Spec.RuntimeClassName = ptr.To(rcName)
	}
	return pod, nil
}

func resolveSandboxKnowledgePackMounts(
	declared []workercore.ModelDeploymentForgerKnowledgePack,
	resolved []SandboxKnowledgePackMount,
) ([]SandboxKnowledgePackMount, error) {
	if len(resolved) > 0 {
		seen := make(map[string]struct{}, len(resolved))
		out := make([]SandboxKnowledgePackMount, 0, len(resolved))
		for i, m := range resolved {
			name := strings.TrimSpace(m.Name)
			if name == "" || len(kvalidation.IsDNS1123Label(name)) > 0 {
				return nil, fmt.Errorf("knowledgePackMounts[%d].name %q must be a valid DNS-1123 label", i, m.Name)
			}
			if len(name) > MaxKnowledgePackNameLen {
				return nil, fmt.Errorf("knowledgePackMounts[%d].name %q exceeds %d characters", i, name, MaxKnowledgePackNameLen)
			}
			if _, dup := seen[name]; dup {
				return nil, fmt.Errorf("duplicate knowledgePackMount %q", name)
			}
			if m.VolumeSource.PersistentVolumeClaim != nil || m.VolumeSource.HostPath != nil {
				return nil, fmt.Errorf("knowledgePackMount %q must not use PersistentVolumeClaim or HostPath", name)
			}
			if m.VolumeSource.CSI == nil && m.VolumeSource.Image == nil {
				return nil, fmt.Errorf("knowledgePackMount %q must specify a CSI or Image volume source", name)
			}
			var vs core.VolumeSource
			m.VolumeSource.DeepCopyInto(&vs)
			if vs.CSI != nil {
				vs.CSI.ReadOnly = ptr.To(true)
			}
			seen[name] = struct{}{}
			out = append(out, SandboxKnowledgePackMount{
				Name:         name,
				VolumeSource: vs,
			})
		}
		return out, nil
	}
	if len(declared) == 0 {
		return nil, nil
	}
	seen := make(map[string]struct{}, len(declared))
	out := make([]SandboxKnowledgePackMount, 0, len(declared))
	for i, kp := range declared {
		name := strings.TrimSpace(kp.Name)
		if name == "" || len(kvalidation.IsDNS1123Label(name)) > 0 {
			return nil, fmt.Errorf("knowledgePacks[%d].name %q must be a valid DNS-1123 label", i, kp.Name)
		}
		if len(name) > MaxKnowledgePackNameLen {
			return nil, fmt.Errorf("knowledgePacks[%d].name %q exceeds %d characters", i, name, MaxKnowledgePackNameLen)
		}
		if _, dup := seen[name]; dup {
			return nil, fmt.Errorf("duplicate knowledgePack %q", name)
		}
		switch {
		case kp.Source.Image != nil && kp.Source.ArtifactRef == nil:
			ref := strings.TrimSpace(kp.Source.Image.Reference)
			if ref == "" {
				return nil, fmt.Errorf("knowledgePacks[%d].source.image.reference must not be empty", i)
			}
			repoPart, digestPart, hasAt := strings.Cut(ref, "@")
			if !hasAt || strings.TrimSpace(repoPart) == "" || ValidateSHA256Digest(digestPart) != nil {
				return nil, fmt.Errorf("knowledgePacks[%d].source.image.reference %q must pin @sha256:<64 hex>", i, ref)
			}
			seen[name] = struct{}{}
			out = append(out, SandboxKnowledgePackMount{
				Name: name,
				VolumeSource: core.VolumeSource{
					Image: &core.ImageVolumeSource{
						Reference:  ref,
						PullPolicy: core.PullIfNotPresent,
					},
				},
			})
		case kp.Source.ArtifactRef != nil && kp.Source.Image == nil:
			return nil, fmt.Errorf("knowledgePacks[%d] (%q) artifactRef requires resolved CSI KnowledgePackMounts", i, name)
		default:
			return nil, fmt.Errorf("knowledgePacks[%d] (%q) must specify exactly one of artifactRef or image", i, name)
		}
	}
	return out, nil
}

var sandboxDefaultScratchEnvVars = []core.EnvVar{
	{Name: "HOME", Value: "/tmp"},
	{Name: "TMPDIR", Value: "/tmp"},
	{Name: "TRITON_CACHE_DIR", Value: "/tmp/triton"},
	{Name: "TORCHINDUCTOR_CACHE_DIR", Value: "/tmp/inductor"},
	{Name: "XDG_CACHE_HOME", Value: "/tmp/cache"},
}

// Keep in sync with ROCm no-intercept defaults in forgevo-measure / forgevo-verifier.
var rocmBenchmarkNoInterceptEnvVars = []core.EnvVar{
	{Name: "HSA_TOOLS_DISABLE_REGISTER", Value: "1"},
	{Name: "ROCPROFILER_REGISTER_ENABLED", Value: "0"},
	{Name: "ROCPROFILER_SET_ROCPROFILER_REGISTER_LIBRARY", Value: "0"},
}

func mockRunnerEnvVars(
	stateOutput *workercore.ModelDeploymentForgerSandboxStateOutput,
	engineImage string,
	kbDir string,
) []core.EnvVar {
	env := make([]core.EnvVar, 0, 4+len(sandboxDefaultScratchEnvVars))
	env = append(env, stateDirEnvVars(stateOutput)...)
	env = append(env,
		core.EnvVar{Name: envForgeEngineImage, Value: engineImage},
		core.EnvVar{Name: envForgeKBDir, Value: kbDir},
	)
	env = append(env, sandboxDefaultScratchEnvVars...)
	return env
}

func buildSandboxRunnerEnv(
	userEnv []workercore.ModelDeploymentForgerSandboxEnvVar,
	stateOutput *workercore.ModelDeploymentForgerSandboxStateOutput,
	engineImage string,
	kbDir string,
) []core.EnvVar {
	env := make([]core.EnvVar, 0, 6+len(sandboxDefaultScratchEnvVars)+len(userEnv))
	env = append(env,
		core.EnvVar{Name: envForgeInputDir, Value: InputMountPath},
		core.EnvVar{Name: envForgeOutputDir, Value: OutputMountPath},
	)
	env = append(env, stateDirEnvVars(stateOutput)...)
	env = append(env,
		core.EnvVar{Name: envForgeEngineImage, Value: engineImage},
		core.EnvVar{Name: envForgeKBDir, Value: kbDir},
	)
	userDefined := make(map[string]struct{}, len(userEnv))
	for i := range userEnv {
		name := strings.TrimSpace(userEnv[i].Name)
		if name != "" {
			userDefined[name] = struct{}{}
		}
	}
	for _, def := range sandboxDefaultScratchEnvVars {
		if _, exists := userDefined[def.Name]; !exists {
			env = append(env, def)
		}
	}
	for i := range userEnv {
		ev := &userEnv[i]
		name := strings.TrimSpace(ev.Name)
		if name == "" || strings.HasPrefix(strings.ToUpper(name), reservedForgeEnvPrefix) {
			continue
		}
		out := core.EnvVar{
			Name:  name,
			Value: ev.Value,
		}
		if ev.ValueFrom != nil {
			var src core.EnvVarSource
			if ev.ValueFrom.ConfigMapKeyRef != nil {
				src.ConfigMapKeyRef = ev.ValueFrom.ConfigMapKeyRef.DeepCopy()
			}
			if ev.ValueFrom.SecretKeyRef != nil {
				src.SecretKeyRef = ev.ValueFrom.SecretKeyRef.DeepCopy()
			}
			if src.ConfigMapKeyRef != nil || src.SecretKeyRef != nil {
				out.ValueFrom = &src
			}
		}
		env = append(env, out)
	}
	return env
}

// runnerVolumeMounts mounts the input ConfigMap read-only, the output and /tmp emptyDirs writable,
// and any resolved knowledgePacks read-only under /var/run/gpustack/forge/kb/<name> on
// forge-runner only. When stateOutput is enabled, both the campaign-state emptyDir and the
// step-coordination emptyDir are mounted writable on forge-runner, and in External mode the
// forge-tools emptyDir carrying gpustack-forge-step is mounted read-only.
func runnerVolumeMounts(stateEnabled, mountTools bool, kbMounts []SandboxKnowledgePackMount) []core.VolumeMount {
	mounts := make([]core.VolumeMount, 0, 6+len(kbMounts))
	mounts = append(mounts,
		core.VolumeMount{Name: InputVolumeName, MountPath: InputMountPath, ReadOnly: true},
		core.VolumeMount{Name: OutputVolumeName, MountPath: OutputMountPath},
		core.VolumeMount{Name: TmpVolumeName, MountPath: TmpMountPath},
	)
	if stateEnabled {
		mounts = append(mounts,
			core.VolumeMount{Name: StateVolumeName, MountPath: StateMountPath},
			core.VolumeMount{Name: StepVolumeName, MountPath: StepMountPath},
		)
	}
	if mountTools {
		mounts = append(mounts, core.VolumeMount{Name: ToolsVolumeName, MountPath: ToolsMountPath, ReadOnly: true})
	}
	for _, kb := range kbMounts {
		mounts = append(mounts, core.VolumeMount{
			Name:      KBVolumeName(kb.Name),
			MountPath: path.Join(KBMountBasePath, kb.Name),
			ReadOnly:  true,
		})
	}
	return mounts
}

// verifierVolumeMounts mounts input and output read-only, verified and /tmp writable, the staged
// forgevo runtime bundle read-only in External mode, and forge-step plus forge-tools read-only
// when state-preserving step wrapping is enabled.
func verifierVolumeMounts(stateEnabled, mountPlugin, mountTools bool) []core.VolumeMount {
	mounts := []core.VolumeMount{
		{Name: InputVolumeName, MountPath: InputMountPath, ReadOnly: true},
		{Name: OutputVolumeName, MountPath: OutputMountPath, ReadOnly: true},
		{Name: VerifiedVolumeName, MountPath: VerifiedMountPath},
		{Name: TmpVolumeName, MountPath: TmpMountPath},
	}
	if mountPlugin {
		mounts = append(mounts, EnginePluginVolumeMountReadOnly())
	}
	if stateEnabled {
		mounts = append(mounts, core.VolumeMount{Name: StepVolumeName, MountPath: StepMountPath, ReadOnly: true})
	}
	if mountTools {
		mounts = append(mounts, core.VolumeMount{Name: ToolsVolumeName, MountPath: ToolsMountPath, ReadOnly: true})
	}
	return mounts
}

// stateDirEnvVars renders the operator-injected GPUSTACK_FORGE_STATE_DIR and
// GPUSTACK_FORGE_PREVIOUS_STATE_DIR variables for forge-runner. Both are always injected (empty
// when unmounted) so explicit Env entries shadow any envFrom key of the same name.
func stateDirEnvVars(stateOutput *workercore.ModelDeploymentForgerSandboxStateOutput) []core.EnvVar {
	stateDir := ""
	if stateOutput != nil && stateOutput.Enabled {
		stateDir = StateMountPath
	}
	return []core.EnvVar{
		{Name: EnvForgeStateDir, Value: stateDir},
		{Name: EnvForgePreviousStateDir, Value: ""},
	}
}

// StepTermination is the logical outcome of a ForgeSandbox init container, whether wrapped by
// the state-preserving step runner or executed directly.
type StepTermination = modelstore.StepTermination

// ParseStepTermination extracts the logical exit code, skip flag, and concise last-line diagnostic
// from a container's Terminated state.
func ParseStepTermination(state *core.ContainerStateTerminated) StepTermination {
	return modelstore.ParseStepTermination(state)
}

// LastNonEmptyLine returns the trimmed last non-empty line of message, normalizing CRLF and CR
// line breaks so single-line messages and multi-line tracebacks both yield a concise diagnostic.
func LastNonEmptyLine(message string) string {
	return modelstore.LastNonEmptyLine(message)
}

// FormatStepSkipped formats the termination-log payload written when a wrapped step is skipped.
func FormatStepSkipped() string {
	return forgerstep.FormatSkipped()
}

// FormatStepSkippedWithMessage formats the termination-log payload written when a wrapped step is
// skipped with a concise diagnostic reason.
func FormatStepSkippedWithMessage(message string) string {
	return forgerstep.FormatSkippedWithMessage(message)
}

// FormatStepTermination formats the gpustack-step-v1 termination-log payload capped at
// MaxStepTerminationBytes (4096 bytes).
func FormatStepTermination(exitCode int32, message string) string {
	return forgerstep.FormatTermination(exitCode, message)
}

func mergeImagePullSecrets(
	roleSecrets, sandboxSecrets []core.LocalObjectReference,
) []core.LocalObjectReference {
	total := len(roleSecrets) + len(sandboxSecrets)
	if total == 0 {
		return nil
	}
	seen := make(map[string]struct{}, total)
	merged := make([]core.LocalObjectReference, 0, total)
	for _, list := range [][]core.LocalObjectReference{roleSecrets, sandboxSecrets} {
		for _, ref := range list {
			name := strings.TrimSpace(ref.Name)
			if name == "" {
				continue
			}
			if _, ok := seen[name]; ok {
				continue
			}
			seen[name] = struct{}{}
			merged = append(merged, core.LocalObjectReference{Name: name})
		}
	}
	if len(merged) == 0 {
		return nil
	}
	return merged
}

func verifierArgs(reportPath string, thresholds *VerificationThresholds) []string {
	args := []string{
		"--input-dir", InputMountPath,
		"--output-dir", OutputMountPath,
		"--report-path", reportPath,
	}
	if thresholds != nil {
		args = append(args,
			"--min-speedup-ratio", strconv.FormatFloat(thresholds.MinSpeedupRatio, 'f', -1, 64),
			"--atol", strconv.FormatFloat(thresholds.Atol, 'g', -1, 64),
			"--rtol", strconv.FormatFloat(thresholds.Rtol, 'g', -1, 64),
		)
	}
	return args
}

func resolveSandboxManufacturer(spec SandboxPodSpec) (string, error) {
	var detailManu string
	if spec.AcceleratorType != nil {
		detailManu = strings.TrimSpace(spec.AcceleratorType.Status.Detail.Manufacturer)
	}
	rawManu := detailManu
	if rawManu == "" {
		rawManu = strings.TrimSpace(spec.Manufacturer)
	}
	if rawManu == "" {
		rawManu = strings.TrimSpace(spec.Hardware.Manufacturer)
	}
	normManu, err := modelkernelkey.NormalizeManufacturer(rawManu)
	if err != nil {
		return "", fmt.Errorf("resolve accelerator manufacturer: %w", err)
	}
	if detailManu != "" && nodefeature.GetAcceleratableResourceName(detailManu, workercore.DeviceAllocationModeExclusive) != "" {
		return detailManu, nil
	}
	return normManu, nil
}

func buildSandboxContainerResources(spec SandboxPodSpec) (core.ResourceRequirements, error) {
	rr := core.ResourceRequirements{
		Requests: core.ResourceList{},
		Limits:   core.ResourceList{},
	}
	res := spec.SandboxSpec.Resources
	oneCard := *resource.NewQuantity(1, resource.DecimalSI)

	var (
		partProfile string
		memPct      int32
		coresPct    int32
	)
	if res != nil {
		partProfile = res.AcceleratorPartitionedProfile
		memPct = res.AcceleratorSlicedMemoryPercentage
		coresPct = res.AcceleratorSlicedCoresPercentage
	}

	if memPct < 0 || memPct > 100 {
		return rr, fmt.Errorf("acceleratorSlicedMemoryPercentage %d must be between 0 and 100", memPct)
	}
	if coresPct < 0 || coresPct > 100 {
		return rr, fmt.Errorf("acceleratorSlicedCoresPercentage %d must be between 0 and 100", coresPct)
	}

	switch {
	case partProfile != "":
		if memPct > 0 || coresPct > 0 {
			return rr, errors.New(
				"acceleratorPartitionedProfile is mutually exclusive with " +
					"acceleratorSlicedMemoryPercentage and acceleratorSlicedCoresPercentage",
			)
		}
		if strings.TrimSpace(partProfile) != partProfile {
			return rr, fmt.Errorf("invalid acceleratorPartitionedProfile %q: must not contain surrounding whitespace", partProfile)
		}
		manu, err := resolveSandboxManufacturer(spec)
		if err != nil {
			return rr, err
		}
		partCardResName := nodefeature.GetAcceleratableResourceName(manu, workercore.DeviceAllocationModePartitioned)
		partProfileResName := nodefeature.GetAcceleratablePartitionedProfileResourceName(manu, partProfile)
		if partCardResName == "" || partProfileResName == "" {
			return rr, fmt.Errorf("manufacturer %q or partition profile %q does not yield valid partitioned resource names", manu, partProfile)
		}
		rr.Requests[partCardResName] = oneCard.DeepCopy()
		rr.Limits[partCardResName] = oneCard.DeepCopy()
		rr.Requests[partProfileResName] = oneCard.DeepCopy()
		rr.Limits[partProfileResName] = oneCard.DeepCopy()

	case memPct > 0:
		if spec.AcceleratorType != nil && !spec.AcceleratorType.Status.Detail.IsLogicallySliceable() {
			return rr, fmt.Errorf("accelerator type %q does not support logical slicing", spec.AcceleratorType.Name)
		}
		manu, err := resolveSandboxManufacturer(spec)
		if err != nil {
			return rr, err
		}
		if nodefeature.GetAcceleratableResourceName(manu, workercore.DeviceAllocationModeExclusive) == "" {
			return rr, fmt.Errorf("manufacturer %q yields no accelerator resource name", manu)
		}
		slicedResName := nodefeature.GetAcceleratableResourceName(manu, workercore.DeviceAllocationModeSliced)
		memResName := nodefeature.GetAcceleratableSlicedMemoryPercentageResourceName(manu)
		coresResName := nodefeature.GetAcceleratableSlicedCoresPercentageResourceName(manu)
		if slicedResName == "" || memResName == "" || coresResName == "" {
			return rr, fmt.Errorf("manufacturer %q yields empty sliced accelerator resource names", manu)
		}
		memQ := *resource.NewQuantity(int64(memPct), resource.DecimalSI)
		coresQ := *resource.NewQuantity(int64(coresPct), resource.DecimalSI)
		rr.Requests[slicedResName] = oneCard.DeepCopy()
		rr.Limits[slicedResName] = oneCard.DeepCopy()
		rr.Requests[memResName] = memQ.DeepCopy()
		rr.Limits[memResName] = memQ.DeepCopy()
		rr.Requests[coresResName] = coresQ.DeepCopy()
		rr.Limits[coresResName] = coresQ.DeepCopy()

	default:
		if coresPct > 0 {
			return rr, errors.New("acceleratorSlicedCoresPercentage requires acceleratorSlicedMemoryPercentage > 0")
		}
		accelResName := spec.AcceleratorResourceName
		if accelResName == "" {
			manu, err := resolveSandboxManufacturer(spec)
			if err != nil {
				return rr, err
			}
			accelResName = nodefeature.GetAcceleratableResourceName(manu, workercore.DeviceAllocationModeExclusive)
			if accelResName == "" {
				return rr, fmt.Errorf("manufacturer %q yields no exclusive accelerator resource name", manu)
			}
		}
		rr.Requests[accelResName] = oneCard.DeepCopy()
		rr.Limits[accelResName] = oneCard.DeepCopy()
	}

	if res != nil {
		if res.CPU != nil && res.CPU.Sign() > 0 {
			rr.Requests[core.ResourceCPU] = res.CPU.DeepCopy()
			rr.Limits[core.ResourceCPU] = res.CPU.DeepCopy()
		}
		if res.RAM != nil && res.RAM.Sign() > 0 {
			rr.Requests[core.ResourceMemory] = res.RAM.DeepCopy()
			rr.Limits[core.ResourceMemory] = res.RAM.DeepCopy()
		}
		if res.LocalStorage != nil && res.LocalStorage.Sign() > 0 {
			rr.Requests[core.ResourceEphemeralStorage] = res.LocalStorage.DeepCopy()
			rr.Limits[core.ResourceEphemeralStorage] = res.LocalStorage.DeepCopy()
		}
	}

	return rr, nil
}

// sandboxPodSecurityContext applies Kubernetes PSA baseline pod-level hardening without forcing
// RunAsNonRoot/RunAsUser/RunAsGroup/FSGroup. Stock vLLM/SGLang verifier images and GPU/ROCm
// runner toolchains commonly default to UID 0 (and require root-accessible /dev/kfd or CUDA
// driver paths), so the effective UID stays the container image's default USER while every
// container enforces Privileged=false, AllowPrivilegeEscalation=false, ReadOnlyRootFilesystem=true,
// Capabilities.Drop=["ALL"], and SeccompProfile=RuntimeDefault.
func sandboxPodSecurityContext() *core.PodSecurityContext {
	return &core.PodSecurityContext{
		SeccompProfile: &core.SeccompProfile{
			Type: core.SeccompProfileTypeRuntimeDefault,
		},
	}
}

// sandboxContainerSecurityContext enforces PSA baseline container hardening (non-privileged,
// no privilege escalation, read-only root filesystem, all Linux capabilities dropped, and
// RuntimeDefault seccomp) while leaving RunAsUser/RunAsNonRoot unset so each container runs
// under its image's default USER.
func sandboxContainerSecurityContext() *core.SecurityContext {
	return &core.SecurityContext{
		Privileged:               ptr.To(false),
		AllowPrivilegeEscalation: ptr.To(false),
		ReadOnlyRootFilesystem:   ptr.To(true),
		Capabilities: &core.Capabilities{
			Drop: []core.Capability{"ALL"},
		},
		SeccompProfile: &core.SeccompProfile{
			Type: core.SeccompProfileTypeRuntimeDefault,
		},
	}
}

func sandboxCommonLabels(forgerName, roleName string, generation int64) map[string]string {
	return map[string]string{
		SandboxLabelName:       sandboxLabelValueName,
		SandboxLabelInstance:   SafeLabelValue(forgerName),
		SandboxLabelComponent:  sandboxLabelValueComponent,
		SandboxLabelManagedBy:  sandboxLabelValueManagedBy,
		SandboxLabelRole:       SafeLabelValue(roleName),
		SandboxLabelGeneration: strconv.FormatInt(generation, 10),
	}
}

// SafeLabelValue returns a valid Kubernetes label value (<= 63 chars) derived from raw,
// preserving valid label values verbatim and hashing longer or non-label-safe strings.
func SafeLabelValue(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if len(trimmed) <= kvalidation.DNS1123LabelMaxLength && len(kvalidation.IsValidLabelValue(trimmed)) == 0 {
		return trimmed
	}
	sum := sha256.Sum256([]byte(trimmed))
	suffix := hex.EncodeToString(sum[:])[:8]

	prefix := safeConfigMapKeyCharRe.ReplaceAllString(trimmed, "-")
	prefix = strings.TrimLeft(prefix, "._-")
	maxPrefixLen := kvalidation.DNS1123LabelMaxLength - 1 - len(suffix)
	if len(prefix) > maxPrefixLen {
		prefix = prefix[:maxPrefixLen]
	}
	prefix = strings.TrimRight(prefix, "._-")
	if prefix == "" {
		return suffix
	}
	return prefix + "-" + suffix
}

func forgerControllerOwnerRef(forger *workercore.ModelDeploymentForger) meta.OwnerReference {
	return meta.OwnerReference{
		APIVersion:         workercore.SchemeGroupVersion.String(),
		Kind:               "ModelDeploymentForger",
		Name:               forger.Name,
		UID:                forger.UID,
		Controller:         ptr.To(true),
		BlockOwnerDeletion: ptr.To(true),
	}
}

func sanitizeConfigMapSegment(raw string) string {
	cleaned := safeConfigMapKeyCharRe.ReplaceAllString(strings.TrimSpace(raw), "_")
	cleaned = strings.Trim(cleaned, "._-")
	if cleaned == "" {
		return "op"
	}
	if len(cleaned) > 120 {
		cleaned = cleaned[:120]
	}
	return cleaned
}

func marshalCompactJSON(v any) ([]byte, error) {
	return json.Marshal(v)
}

// DeriveRunnerWallTimeBudgetSeconds derives the soft wall-clock budget (in seconds) written to
// forge-request.json for forge-runner from the Pod's ActiveDeadlineSeconds. Reserving headroom up
// to DefaultSandboxRunnerHeadroomSeconds (30m, capped at 40% of shorter deadlines) ensures
// forge-runner always stops gracefully and flushes dispatch-manifest.json before Kubelet sends
// DeadlineExceeded (e.g. default 4500s / 75m -> 2700s / 45m).
func DeriveRunnerWallTimeBudgetSeconds(activeDeadlineSeconds int64) int64 {
	if activeDeadlineSeconds <= 0 {
		activeDeadlineSeconds = DefaultSandboxTimeoutSeconds
	}
	headroom := min(DefaultSandboxRunnerHeadroomSeconds, activeDeadlineSeconds*2/5)
	return max(1, activeDeadlineSeconds-headroom)
}
