package worker

import (
	"context"
	"errors"

	kerrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/registry/rest"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"

	worker "gpustack.ai/gpustack/api/worker/v1"
	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/extensionapi"
)

var _ extensionapi.CurdProxyOnCreateBeforeAdvice[*worker.ModelDeploymentForgerStateArtifact] = (*ModelDeploymentForgerStateArtifactHandler)(nil)

// ModelDeploymentForgerStateArtifactHandler exposes the v1 view of a
// v1alpha1.ModelDeploymentForgerStateArtifact.
//
// No writable status subresource is served: the proxy writes with the worker's identity, which the
// v1alpha1 status guard admits, and the next sandbox's state mount decision trusts status. Status
// is read through the main resource.
type ModelDeploymentForgerStateArtifactHandler struct {
	extensionapi.ObjectInfo
	extensionapi.CurdOperations
}

func (h *ModelDeploymentForgerStateArtifactHandler) SetupHandler(
	_ context.Context, opts extensionapi.SetupOptions,
) (schema.GroupVersionResource, map[string]rest.Storage, error) {
	gvr := worker.SchemeGroupVersionResource("modeldeploymentforgerstateartifacts")
	table, err := modelDeploymentForgerStateArtifactTable()
	if err != nil {
		return gvr, nil, err
	}
	h.ObjectInfo = &worker.ModelDeploymentForgerStateArtifact{}
	h.CurdOperations = extensionapi.WithCurdProxy[
		*worker.ModelDeploymentForgerStateArtifact, *worker.ModelDeploymentForgerStateArtifactList,
		*workercore.ModelDeploymentForgerStateArtifact, *workercore.ModelDeploymentForgerStateArtifactList,
	](table, h, opts.Manager.GetClient().(ctrlcli.WithWatch), opts.Manager.GetAPIReader())
	return gvr, map[string]rest.Storage{}, nil
}

func modelDeploymentForgerStateArtifactTable() (rest.TableConvertor, error) {
	return extensionapi.NewJSONPathTemplateTableConvertor(
		extensionapi.JSONPathTemplateColumn("Forger", "{.spec.forgerRef.name}"),
		extensionapi.JSONPathTemplateColumn("Role", "{.spec.role}"),
		extensionapi.JSONPathTemplateColumn("Generation", "{.spec.generation}"),
		extensionapi.JSONPathTemplateColumn("Ready", "{.status.nodes.ready}"),
		extensionapi.JSONPathTemplateColumn("Resolved", "{.status.conditions[?(@.type=='Resolved')].status}"),
	)
}

func (h *ModelDeploymentForgerStateArtifactHandler) New() runtime.Object {
	return &worker.ModelDeploymentForgerStateArtifact{}
}

func (h *ModelDeploymentForgerStateArtifactHandler) Destroy() {}

func (h *ModelDeploymentForgerStateArtifactHandler) NewList() runtime.Object {
	return &worker.ModelDeploymentForgerStateArtifactList{}
}

func (h *ModelDeploymentForgerStateArtifactHandler) NewListForProxy() runtime.Object {
	return &workercore.ModelDeploymentForgerStateArtifactList{}
}

func (h *ModelDeploymentForgerStateArtifactHandler) CastObjectTo(
	obj *worker.ModelDeploymentForgerStateArtifact,
) *workercore.ModelDeploymentForgerStateArtifact {
	return (*workercore.ModelDeploymentForgerStateArtifact)(obj)
}

func (h *ModelDeploymentForgerStateArtifactHandler) CastObjectFrom(
	_ context.Context, obj *workercore.ModelDeploymentForgerStateArtifact,
) *worker.ModelDeploymentForgerStateArtifact {
	return (*worker.ModelDeploymentForgerStateArtifact)(obj)
}

// BeforeOnCreate rejects spec.source.nodeStore on the public v1 proxy before forwarding with the
// worker's own identity, preserving the worker-only creation boundary enforced on v1alpha1.
// nodeStore is the only source, so this refuses every create through v1.
func (h *ModelDeploymentForgerStateArtifactHandler) BeforeOnCreate(
	_ context.Context, obj *worker.ModelDeploymentForgerStateArtifact, _ *ctrlcli.CreateOptions,
) error {
	if obj != nil && obj.Spec.Source.NodeStore != nil {
		return kerrors.NewForbidden(
			worker.SchemeGroupVersionResource("modeldeploymentforgerstateartifacts").GroupResource(),
			obj.Name,
			errors.New("NodeStoreSourceForbidden: only the operator worker may create a ModelDeploymentForgerStateArtifact with spec.source.nodeStore"),
		)
	}
	return nil
}
