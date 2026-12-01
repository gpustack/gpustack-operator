package worker

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	genericapirequest "k8s.io/apiserver/pkg/endpoints/request"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	gpustack "gpustack.ai/gpustack/api/v1"
	worker "gpustack.ai/gpustack/api/worker/v1"
	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/extensionapi"
	"gpustack.ai/gpustack/pkg/kubeclients/kubernetes/scheme"
)

func TestModelDeploymentForgerStateArtifactHandlerAndTable(t *testing.T) {
	_, hasStatus := any(&worker.ModelDeploymentForgerStateArtifact{}).(extensionapi.ObjectWithStatusSubResource)
	assert.False(t, hasStatus, "v1 ModelDeploymentForgerStateArtifact must serve no writable status subresource")

	h := new(ModelDeploymentForgerStateArtifactHandler)
	assert.IsType(t, &worker.ModelDeploymentForgerStateArtifact{}, h.New())
	assert.IsType(t, &worker.ModelDeploymentForgerStateArtifactList{}, h.NewList())
	assert.IsType(t, &workercore.ModelDeploymentForgerStateArtifactList{}, h.NewListForProxy())

	public := &worker.ModelDeploymentForgerStateArtifact{
		ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "qwen-forger-decode-gen-2-state"},
	}
	coreObj := h.CastObjectTo(public)
	require.NotNil(t, coreObj)
	assert.Equal(t, "qwen-forger-decode-gen-2-state", coreObj.Name)
	back := h.CastObjectFrom(context.Background(), coreObj)
	require.NotNil(t, back)
	assert.Equal(t, "qwen-forger-decode-gen-2-state", back.Name)

	table, err := modelDeploymentForgerStateArtifactTable()
	require.NoError(t, err)

	artifact := &worker.ModelDeploymentForgerStateArtifact{
		ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "qwen-forger-decode-gen-2-state"},
		Spec: workercore.ModelDeploymentForgerStateArtifactSpec{
			ForgerRef: workercore.ModelDeploymentForgerStateArtifactForgerReference{
				Name: "qwen-forger",
			},
			Role:       "decode",
			Generation: 2,
		},
		Status: workercore.ModelDeploymentForgerStateArtifactStatus{
			Nodes: &workercore.ModelArtifactNodes{Ready: 1},
			Conditions: []gpustack.Condition{
				{Type: workercore.ModelDeploymentForgerStateArtifactConditionTypeResolved, Status: meta.ConditionTrue},
			},
		},
	}

	got, err := table.ConvertToTable(context.Background(), artifact, nil)
	require.NoError(t, err)
	require.Len(t, got.Rows, 1)

	headers := make([]string, 0, len(got.ColumnDefinitions))
	for _, c := range got.ColumnDefinitions {
		headers = append(headers, c.Name)
	}
	assert.Equal(t, []string{
		"Name", "Forger", "Role", "Generation", "Ready", "Resolved", "Age",
	}, headers)
}

func TestModelDeploymentForgerStateArtifactHandler_BeforeOnCreate(t *testing.T) {
	ctx := context.Background()
	digest := "sha256:" + strings.Repeat("c", 64)

	cases := []struct {
		name          string
		source        workercore.ModelDeploymentForgerStateArtifactSource
		wantForbidden bool
	}{
		{
			name: "nodeStore source is forbidden on v1 create",
			source: workercore.ModelDeploymentForgerStateArtifactSource{
				NodeStore: &workercore.ModelDeploymentForgerStateArtifactNodeStoreSource{
					ManifestDigest: digest,
					SeedNode:       "node-1",
				},
			},
			wantForbidden: true,
		},
		{
			name:   "missing nodeStore passes BeforeOnCreate and is refused by v1alpha1 validation",
			source: workercore.ModelDeploymentForgerStateArtifactSource{},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fakeCli := ctrlfake.NewClientBuilder().WithScheme(scheme.Scheme).Build()
			table, err := modelDeploymentForgerStateArtifactTable()
			require.NoError(t, err)
			h := &ModelDeploymentForgerStateArtifactHandler{ObjectInfo: &worker.ModelDeploymentForgerStateArtifact{}}
			h.CurdOperations = extensionapi.WithCurdProxy[
				*worker.ModelDeploymentForgerStateArtifact, *worker.ModelDeploymentForgerStateArtifactList,
				*workercore.ModelDeploymentForgerStateArtifact, *workercore.ModelDeploymentForgerStateArtifactList,
			](table, h, fakeCli, fakeCli)

			obj := &worker.ModelDeploymentForgerStateArtifact{
				ObjectMeta: meta.ObjectMeta{Namespace: "team-a", Name: "artifact-1"},
				Spec:       workercore.ModelDeploymentForgerStateArtifactSpec{Source: tc.source},
			}

			gvr := worker.SchemeGroupVersionResource("modeldeploymentforgerstateartifacts")
			reqCtx := genericapirequest.WithRequestInfo(
				genericapirequest.WithNamespace(ctx, "team-a"),
				&genericapirequest.RequestInfo{
					APIGroup:   gvr.Group,
					APIVersion: gvr.Version,
					Resource:   gvr.Resource,
				},
			)
			err = h.BeforeOnCreate(reqCtx, obj, &ctrlcli.CreateOptions{})
			if tc.wantForbidden {
				require.Error(t, err)
				assert.True(t, kerrors.IsForbidden(err))
				assert.Contains(t, err.Error(),
					workercore.ModelDeploymentForgerStateArtifactReasonNodeStoreSourceForbidden)
				return
			}
			require.NoError(t, err)
		})
	}
}
