package worker

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrlrecord "k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
)

// TestModelDeploymentForger_TokenizeRoleExcludedFromTargets holds the forger to the target
// selection rule: a forger that names a Tokenize role alongside a GPU role never reconciles,
// probes, or holds on the Tokenize role, so the GPU role forges as if it were alone.
func TestModelDeploymentForger_TokenizeRoleExcludedFromTargets(t *testing.T) {
	now := time.Date(2026, 12, 24, 12, 30, 0, 0, time.UTC)

	t.Run("a Tokenize role's runtime-control noise does not block GPU forging", func(t *testing.T) {
		md := newForgerTestDeployment(func(d *workercore.ModelDeployment) {
			d.Spec.Roles = append(d.Spec.Roles, workercore.ModelDeploymentRole{
				Name: "tokenize", Kind: workercore.ModelDeploymentRoleKindTokenize, Replicas: 2,
			})
			// A stale runtime-control observation on the Tokenize role is noise the forger
			// must not read as a hold on the GPU role it forges.
			d.Status.Roles = []workercore.ModelDeploymentRoleStatus{
				{Name: "decode", Kind: workercore.ModelDeploymentRoleKindServer},
				{
					Name: "tokenize", Kind: workercore.ModelDeploymentRoleKindTokenize,
					RuntimeControl: &workercore.ModelDeploymentRoleRuntimeControlStatus{
						ObservedGeneration: 1,
						Synced:             false,
						Reason:             ModelDeploymentReasonRuntimeControlReconciling,
					},
				},
			}
		})
		mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
			f.Finalizers = []string{workercore.ModelDeploymentForgerFinalizerKey}
			f.Spec.Roles = append(f.Spec.Roles, workercore.ModelDeploymentForgerRoleSpec{Name: "tokenize"})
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
		blocked := findForgerCondition(&got, workercore.ModelDeploymentForgerConditionTypeBlocked)
		require.NotNil(t, blocked)
		assert.NotEqual(t, meta.ConditionTrue, blocked.Status,
			"the Tokenize role's unsynced runtime control must not block the forger")
		assert.NotContains(t, blocked.Message, "tokenize")

		tokenizeStatus := forgerRoleStatusPtr(&got, "tokenize")
		require.NotNil(t, tokenizeStatus)
		assert.Equal(t, workercore.ModelDeploymentForgerRolePhaseIdle, tokenizeStatus.Phase,
			"the excluded role never leaves Idle")
		assert.Nil(t, tokenizeStatus.ActiveSandbox)
		assert.Zero(t, tokenizeStatus.ActiveGeneration)
	})
}

// TestModelDeploymentForger_TokenizeLiveSLOExcluded holds the live SLO poller and the
// scaler-derived SLO context to the exclusion: a Tokenize role is never polled and never
// inherits the server role's throughput target.
func TestModelDeploymentForger_TokenizeLiveSLOExcluded(t *testing.T) {
	md := &workercore.ModelDeployment{
		Spec: workercore.ModelDeploymentSpec{
			Roles: []workercore.ModelDeploymentRole{
				{Name: "tokenize", Kind: workercore.ModelDeploymentRoleKindTokenize, Replicas: 2},
				{Name: "server", Replicas: 1},
			},
		},
	}
	mdf := newTestModelDeploymentForger(func(f *workercore.ModelDeploymentForger) {
		f.Spec.Roles = []workercore.ModelDeploymentForgerRoleSpec{
			{Name: "tokenize", SLO: &workercore.ModelDeploymentForgerRoleSLOSpec{}},
		}
	})

	t.Run("no phase polls a Tokenize role for live SLO", func(t *testing.T) {
		for _, phase := range []workercore.ModelDeploymentForgerRolePhase{
			"",
			workercore.ModelDeploymentForgerRolePhaseIdle,
			workercore.ModelDeploymentForgerRolePhaseProbing,
			workercore.ModelDeploymentForgerRolePhaseForging,
			workercore.ModelDeploymentForgerRolePhasePromoting,
		} {
			rs := &workercore.ModelDeploymentForgerRoleStatus{Name: "tokenize", Phase: phase}
			assert.False(t, shouldPollForgerRoleLiveSLO(mdf, md, rs),
				"a Tokenize role in phase %q must not be polled for live SLO", phase)
		}
	})

	t.Run("a scaler bound to the target lends no SLO target to a Tokenize role", func(t *testing.T) {
		scaler := scalerTestScaler("scaler", "scaler-uid", workercore.ModelDeploymentScalerModeActive)
		scaler.Spec.Algorithm = workercore.ModelDeploymentScalerAlgorithmSpec{
			Type: workercore.ModelDeploymentScalerAlgorithmTypeTokenThroughput,
			TokenThroughput: &workercore.ModelDeploymentScalerTokenThroughputSpec{
				ServerTargetTokensPerSecond: quantityPointer("100"),
				TTFTTargetMilliseconds:      quantityPointer("500"),
				ITLTargetMilliseconds:       quantityPointer("50"),
				StableWindowSeconds:         60,
			},
		}
		serverRole := &md.Spec.Roles[1]
		serverContext := buildForgeSLOFromScaler(scaler, serverRole)
		require.NotNil(t, serverContext, "the server role borrows the scaler's target")

		tokenizeRole := &md.Spec.Roles[0]
		assert.Nil(t, buildForgeSLOFromScaler(scaler, tokenizeRole),
			"a Tokenize role inherits no server throughput target")
	})
}
