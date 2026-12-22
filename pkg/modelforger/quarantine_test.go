package modelforger

import (
	"testing"

	"github.com/stretchr/testify/assert"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
)

func TestClassifyQuarantineSeverity(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		reason string
		want   workercore.ModelKernelArtifactQuarantineSeverity
	}{
		{
			name:   "CanarySLORegression is Soft",
			reason: workercore.ModelDeploymentForgerReasonCanarySLORegression,
			want:   workercore.ModelKernelArtifactQuarantineSeveritySoft,
		},
		{
			name:   "RolloutTimeout is Soft",
			reason: "RolloutTimeout",
			want:   workercore.ModelKernelArtifactQuarantineSeveritySoft,
		},
		{
			name:   "KernelLoadError is Hard",
			reason: "KernelLoadError",
			want:   workercore.ModelKernelArtifactQuarantineSeverityHard,
		},
		{
			name:   "UnsupportedKernelArtifact is Hard",
			reason: "UnsupportedKernelArtifact",
			want:   workercore.ModelKernelArtifactQuarantineSeverityHard,
		},
		{
			name:   "KernelNotDispatched is Hard",
			reason: workercore.ModelDeploymentForgerReasonKernelNotDispatched,
			want:   workercore.ModelKernelArtifactQuarantineSeverityHard,
		},
		{
			name:   "CanaryPodCrash is Hard",
			reason: workercore.ModelDeploymentForgerReasonCanaryPodCrash,
			want:   workercore.ModelKernelArtifactQuarantineSeverityHard,
		},
		{
			name:   "SourceLost is Hard",
			reason: workercore.ModelKernelArtifactReasonSourceLost,
			want:   workercore.ModelKernelArtifactQuarantineSeverityHard,
		},
		{
			name:   "empty or unknown reason fails closed to Hard",
			reason: "UnknownCustomFault",
			want:   workercore.ModelKernelArtifactQuarantineSeverityHard,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, ClassifyQuarantineSeverity(tc.reason))
		})
	}
}

func TestEffectiveQuarantineSeverity(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		mka  *workercore.ModelKernelArtifact
		want workercore.ModelKernelArtifactQuarantineSeverity
	}{
		{
			name: "nil artifact returns empty",
			mka:  nil,
			want: "",
		},
		{
			name: "unquarantined artifact returns empty even if stale severity present",
			mka: &workercore.ModelKernelArtifact{
				Status: workercore.ModelKernelArtifactStatus{
					Quarantined:        false,
					QuarantineSeverity: workercore.ModelKernelArtifactQuarantineSeverityHard,
				},
			},
			want: "",
		},
		{
			name: "explicit Soft severity respected",
			mka: &workercore.ModelKernelArtifact{
				Status: workercore.ModelKernelArtifactStatus{
					Quarantined:        true,
					QuarantineSeverity: workercore.ModelKernelArtifactQuarantineSeveritySoft,
					QuarantineReason:   workercore.ModelDeploymentForgerReasonCanarySLORegression,
				},
			},
			want: workercore.ModelKernelArtifactQuarantineSeveritySoft,
		},
		{
			name: "explicit Hard severity respected",
			mka: &workercore.ModelKernelArtifact{
				Status: workercore.ModelKernelArtifactStatus{
					Quarantined:        true,
					QuarantineSeverity: workercore.ModelKernelArtifactQuarantineSeverityHard,
					QuarantineReason:   workercore.ModelDeploymentForgerReasonCanarySLORegression,
				},
			},
			want: workercore.ModelKernelArtifactQuarantineSeverityHard,
		},
		{
			name: "legacy quarantined CanarySLORegression without severity infers Soft",
			mka: &workercore.ModelKernelArtifact{
				Status: workercore.ModelKernelArtifactStatus{
					Quarantined:      true,
					QuarantineReason: workercore.ModelDeploymentForgerReasonCanarySLORegression,
				},
			},
			want: workercore.ModelKernelArtifactQuarantineSeveritySoft,
		},
		{
			name: "legacy quarantined RolloutTimeout without severity infers Soft",
			mka: &workercore.ModelKernelArtifact{
				Status: workercore.ModelKernelArtifactStatus{
					Quarantined:      true,
					QuarantineReason: "RolloutTimeout",
				},
			},
			want: workercore.ModelKernelArtifactQuarantineSeveritySoft,
		},
		{
			name: "legacy quarantined KernelLoadError without severity fails closed to Hard",
			mka: &workercore.ModelKernelArtifact{
				Status: workercore.ModelKernelArtifactStatus{
					Quarantined:      true,
					QuarantineReason: "KernelLoadError",
				},
			},
			want: workercore.ModelKernelArtifactQuarantineSeverityHard,
		},
		{
			name: "legacy quarantined unknown reason without severity fails closed to Hard",
			mka: &workercore.ModelKernelArtifact{
				Status: workercore.ModelKernelArtifactStatus{
					Quarantined:      true,
					QuarantineReason: "LegacyUnclassified",
				},
			},
			want: workercore.ModelKernelArtifactQuarantineSeverityHard,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assert.Equal(t, tc.want, EffectiveQuarantineSeverity(tc.mka))
		})
	}
}
