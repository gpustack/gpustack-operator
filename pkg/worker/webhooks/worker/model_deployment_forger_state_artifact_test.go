package worker

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/webhook"
)

const testForgerStateTenantUsername = "system:serviceaccount:team-b:default"

func newTestForgerStateArtifact(mutate ...func(*workercore.ModelDeploymentForgerStateArtifact)) *workercore.ModelDeploymentForgerStateArtifact {
	artifact := &workercore.ModelDeploymentForgerStateArtifact{
		ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "qwen-forger-decode-gen-2-state"},
		Spec: workercore.ModelDeploymentForgerStateArtifactSpec{
			Source: workercore.ModelDeploymentForgerStateArtifactSource{
				NodeStore: &workercore.ModelDeploymentForgerStateArtifactNodeStoreSource{
					ManifestDigest: "sha256:" + strings.Repeat("c", 64),
					SeedNode:       "gpu-node-1",
				},
			},
			ForgerRef: workercore.ModelDeploymentForgerStateArtifactForgerReference{
				Name: "qwen-forger",
				UID:  "forger-uid-1",
			},
			Role:       "decode",
			Generation: 2,
			Compatibility: workercore.ModelDeploymentForgerStateArtifactCompatibility{
				Engine:        workercore.ModelDeploymentEngineVLLM,
				EngineVersion: "0.8",
				Manufacturer:  "nvidia",
				Architecture:  "sm_90a",
			},
		},
	}
	for _, m := range mutate {
		m(artifact)
	}
	return artifact
}

func TestModelDeploymentForgerStateArtifactWebhookValidateCreate(t *testing.T) {
	cases := []struct {
		name        string
		worker      string
		ctx         context.Context
		in          *workercore.ModelDeploymentForgerStateArtifact
		wantField   string
		wantMessage string
	}{
		{
			name:   "worker creates valid state artifact",
			worker: testWorkerUsername,
			ctx:    createAdmissionContext(testWorkerUsername),
			in:     newTestForgerStateArtifact(),
		},
		{
			name:        "tenant cannot create state artifact",
			worker:      testWorkerUsername,
			ctx:         createAdmissionContext(testForgerStateTenantUsername),
			in:          newTestForgerStateArtifact(),
			wantField:   "spec.source.nodeStore",
			wantMessage: workercore.ModelDeploymentForgerStateArtifactReasonNodeStoreSourceForbidden,
		},
		{
			name:        "admin cannot create state artifact",
			worker:      testWorkerUsername,
			ctx:         createAdmissionContext("kubernetes-admin"),
			in:          newTestForgerStateArtifact(),
			wantField:   "spec.source.nodeStore",
			wantMessage: workercore.ModelDeploymentForgerStateArtifactReasonNodeStoreSourceForbidden,
		},
		{
			name:        "unlearned worker identity refuses creation",
			worker:      "",
			ctx:         createAdmissionContext(testWorkerUsername),
			in:          newTestForgerStateArtifact(),
			wantField:   "spec.source.nodeStore",
			wantMessage: workercore.ModelDeploymentForgerStateArtifactReasonNodeStoreSourceForbidden,
		},
		{
			name:        "missing admission request refuses creation",
			worker:      testWorkerUsername,
			ctx:         context.Background(),
			in:          newTestForgerStateArtifact(),
			wantField:   "spec.source.nodeStore",
			wantMessage: workercore.ModelDeploymentForgerStateArtifactReasonNodeStoreSourceForbidden,
		},
		{
			name:   "missing nodeStore source is required",
			worker: testWorkerUsername,
			ctx:    createAdmissionContext(testWorkerUsername),
			in: newTestForgerStateArtifact(func(a *workercore.ModelDeploymentForgerStateArtifact) {
				a.Spec.Source.NodeStore = nil
			}),
			wantField: "spec.source.nodeStore",
		},
		{
			name:   "invalid manifestDigest",
			worker: testWorkerUsername,
			ctx:    createAdmissionContext(testWorkerUsername),
			in: newTestForgerStateArtifact(func(a *workercore.ModelDeploymentForgerStateArtifact) {
				a.Spec.Source.NodeStore.ManifestDigest = "sha256:short"
			}),
			wantField: "spec.source.nodeStore.manifestDigest",
		},
		{
			name:   "blank seedNode",
			worker: testWorkerUsername,
			ctx:    createAdmissionContext(testWorkerUsername),
			in: newTestForgerStateArtifact(func(a *workercore.ModelDeploymentForgerStateArtifact) {
				a.Spec.Source.NodeStore.SeedNode = " "
			}),
			wantField: "spec.source.nodeStore.seedNode",
		},
		{
			name:   "seedNode with surrounding whitespace",
			worker: testWorkerUsername,
			ctx:    createAdmissionContext(testWorkerUsername),
			in: newTestForgerStateArtifact(func(a *workercore.ModelDeploymentForgerStateArtifact) {
				a.Spec.Source.NodeStore.SeedNode = " gpu-node-1 "
			}),
			wantField: "spec.source.nodeStore.seedNode",
		},
		{
			name:   "blank forgerRef name",
			worker: testWorkerUsername,
			ctx:    createAdmissionContext(testWorkerUsername),
			in: newTestForgerStateArtifact(func(a *workercore.ModelDeploymentForgerStateArtifact) {
				a.Spec.ForgerRef.Name = ""
			}),
			wantField: "spec.forgerRef.name",
		},
		{
			name:   "blank forgerRef uid",
			worker: testWorkerUsername,
			ctx:    createAdmissionContext(testWorkerUsername),
			in: newTestForgerStateArtifact(func(a *workercore.ModelDeploymentForgerStateArtifact) {
				a.Spec.ForgerRef.UID = " "
			}),
			wantField: "spec.forgerRef.uid",
		},
		{
			name:   "blank role",
			worker: testWorkerUsername,
			ctx:    createAdmissionContext(testWorkerUsername),
			in: newTestForgerStateArtifact(func(a *workercore.ModelDeploymentForgerStateArtifact) {
				a.Spec.Role = ""
			}),
			wantField: "spec.role",
		},
		{
			name:   "role that is not a DNS-1123 label",
			worker: testWorkerUsername,
			ctx:    createAdmissionContext(testWorkerUsername),
			in: newTestForgerStateArtifact(func(a *workercore.ModelDeploymentForgerStateArtifact) {
				a.Spec.Role = "Decode_Role"
			}),
			wantField: "spec.role",
		},
		{
			name:   "generation below 1",
			worker: testWorkerUsername,
			ctx:    createAdmissionContext(testWorkerUsername),
			in: newTestForgerStateArtifact(func(a *workercore.ModelDeploymentForgerStateArtifact) {
				a.Spec.Generation = 0
			}),
			wantField: "spec.generation",
		},
		{
			name:   "compatibility rejects unsupported engine",
			worker: testWorkerUsername,
			ctx:    createAdmissionContext(testWorkerUsername),
			in: newTestForgerStateArtifact(func(a *workercore.ModelDeploymentForgerStateArtifact) {
				a.Spec.Compatibility.Engine = "TensorRT-LLM"
			}),
			wantField: "spec.compatibility.engine",
		},
		{
			name:   "compatibility rejects unnormalized engineVersion",
			worker: testWorkerUsername,
			ctx:    createAdmissionContext(testWorkerUsername),
			in: newTestForgerStateArtifact(func(a *workercore.ModelDeploymentForgerStateArtifact) {
				a.Spec.Compatibility.EngineVersion = "0.8.5"
			}),
			wantField: "spec.compatibility.engineVersion",
		},
		{
			name:   "compatibility rejects uppercase manufacturer",
			worker: testWorkerUsername,
			ctx:    createAdmissionContext(testWorkerUsername),
			in: newTestForgerStateArtifact(func(a *workercore.ModelDeploymentForgerStateArtifact) {
				a.Spec.Compatibility.Manufacturer = "NVIDIA"
			}),
			wantField: "spec.compatibility.manufacturer",
		},
		{
			name:   "compatibility rejects unnormalized architecture",
			worker: testWorkerUsername,
			ctx:    createAdmissionContext(testWorkerUsername),
			in: newTestForgerStateArtifact(func(a *workercore.ModelDeploymentForgerStateArtifact) {
				a.Spec.Compatibility.Architecture = "9.0a"
			}),
			wantField: "spec.compatibility.architecture",
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			wh := &ModelDeploymentForgerStateArtifactWebhook{worker: c.worker}
			_, err := wh.ValidateCreate(c.ctx, c.in)
			if c.wantField == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assertInvalidField(t, err, c.wantField)
			if c.wantMessage != "" {
				assert.Contains(t, err.Error(), c.wantMessage)
			}
		})
	}
}

func TestModelDeploymentForgerStateArtifactWebhookValidateUpdate(t *testing.T) {
	wh := &ModelDeploymentForgerStateArtifactWebhook{worker: testWorkerUsername}

	t.Run("spec mutation is rejected", func(t *testing.T) {
		old := newTestForgerStateArtifact()
		updated := old.DeepCopy()
		updated.Spec.Generation = 3

		_, err := wh.ValidateUpdate(admissionContext(testWorkerUsername, ""), old, updated)
		require.Error(t, err)
		assertInvalidField(t, err, "spec")
		assert.Contains(t, err.Error(), modelDeploymentForgerStateArtifactIdentityMessage)
	})

	t.Run("spec change during deletion is still refused", func(t *testing.T) {
		now := meta.Now()
		old := newTestForgerStateArtifact()
		old.DeletionTimestamp = &now
		old.Finalizers = []string{"tenant.example/hold"}
		updated := old.DeepCopy()
		updated.Spec.Generation = 3

		_, err := wh.ValidateUpdate(admissionContext(testForgerStateTenantUsername, ""), old, updated)
		require.Error(t, err)
		assertInvalidField(t, err, "spec")
	})

	t.Run("status change is not a spec mutation", func(t *testing.T) {
		old := newTestForgerStateArtifact()
		updated := old.DeepCopy()
		updated.Status.ObservedGeneration = 2

		_, err := wh.ValidateUpdate(admissionContext(testWorkerUsername, ""), old, updated)
		require.NoError(t, err)
	})

	t.Run("metadata and finalizer update is allowed", func(t *testing.T) {
		old := newTestForgerStateArtifact()
		updated := old.DeepCopy()
		updated.Labels = map[string]string{"generation": "2"}

		_, err := wh.ValidateUpdate(admissionContext(testForgerStateTenantUsername, ""), old, updated)
		require.NoError(t, err)
	})

	t.Run("delete is allowed", func(t *testing.T) {
		_, err := wh.ValidateDelete(context.Background(), newTestForgerStateArtifact())
		require.NoError(t, err)
	})
}

func TestModelDeploymentForgerStateArtifactStatusGuard(t *testing.T) {
	cases := []struct {
		name        string
		worker      string
		ctx         context.Context
		terminating bool
		wantRule    string
	}{
		{
			name:   "worker writes status",
			worker: testWorkerUsername,
			ctx:    admissionContext(testWorkerUsername, "status"),
		},
		{
			name:     "tenant writes status",
			worker:   testWorkerUsername,
			ctx:      admissionContext(testForgerStateTenantUsername, "status"),
			wantRule: modelDeploymentForgerStateArtifactStatusRuleWriter,
		},
		{
			name:     "admin writes status",
			worker:   testWorkerUsername,
			ctx:      admissionContext("kubernetes-admin", "status"),
			wantRule: modelDeploymentForgerStateArtifactStatusRuleWriter,
		},
		{
			name:        "tenant writes status of a Terminating artifact",
			worker:      testWorkerUsername,
			ctx:         admissionContext(testForgerStateTenantUsername, "status"),
			terminating: true,
			wantRule:    modelDeploymentForgerStateArtifactStatusRuleWriter,
		},
		{
			name:     "no learned worker identity refuses status writes",
			worker:   "",
			ctx:      admissionContext(testWorkerUsername, "status"),
			wantRule: modelDeploymentForgerStateArtifactStatusRuleWriter,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			old := newTestForgerStateArtifact()
			if c.terminating {
				now := meta.Now()
				old.DeletionTimestamp = &now
				old.Finalizers = []string{"tenant.example/hold"}
			}
			updated := old.DeepCopy()
			updated.Status.ObservedGeneration = 2

			_, err := (&ModelDeploymentForgerStateArtifactWebhook{worker: c.worker}).ValidateUpdate(c.ctx, old, updated)
			if c.wantRule == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), c.wantRule)
		})
	}

	t.Run("missing admission request returns internal error", func(t *testing.T) {
		wh := &ModelDeploymentForgerStateArtifactWebhook{worker: testWorkerUsername}
		err := wh.validateModelDeploymentForgerStateArtifactStatus(context.Background(), newTestForgerStateArtifact())
		require.Error(t, err)
		assert.True(t, kerrors.IsInternalError(err))
	})

	t.Run("implements ReceiveDeletionUpdate", func(t *testing.T) {
		_, ok := any(new(ModelDeploymentForgerStateArtifactWebhook)).(webhook.ReceiveDeletionUpdate)
		assert.True(t, ok)
	})
}
