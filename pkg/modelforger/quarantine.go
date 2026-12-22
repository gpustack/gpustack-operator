package modelforger

import (
	"strings"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
)

// ClassifyQuarantineSeverity maps a promotion rollback reason to Soft (environmental or Canary SLO
// rollback eligible for explicit re-promotion) or Hard (runtime, crash, ABI, dispatch, or source
// fault that must never be re-promoted). Unknown reasons fail closed as Hard.
func ClassifyQuarantineSeverity(reason string) workercore.ModelKernelArtifactQuarantineSeverity {
	switch strings.TrimSpace(reason) {
	case workercore.ModelDeploymentForgerReasonCanarySLORegression,
		workercore.ModelDeploymentForgerReasonRolloutTimeout:
		return workercore.ModelKernelArtifactQuarantineSeveritySoft
	default:
		return workercore.ModelKernelArtifactQuarantineSeverityHard
	}
}

// EffectiveQuarantineSeverity returns the effective quarantine severity of mka. It returns an
// empty string when mka is not quarantined. Legacy quarantined objects without an explicit
// QuarantineSeverity infer Soft only for known soft rollback reasons and fail closed to Hard
// otherwise.
func EffectiveQuarantineSeverity(
	mka *workercore.ModelKernelArtifact,
) workercore.ModelKernelArtifactQuarantineSeverity {
	if mka == nil || !mka.Status.Quarantined {
		return ""
	}
	switch mka.Status.QuarantineSeverity {
	case workercore.ModelKernelArtifactQuarantineSeverityHard,
		workercore.ModelKernelArtifactQuarantineSeveritySoft:
		return mka.Status.QuarantineSeverity
	default:
		return ClassifyQuarantineSeverity(mka.Status.QuarantineReason)
	}
}
