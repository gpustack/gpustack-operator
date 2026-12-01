package v1

import (
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
)

// ModelDeploymentForgerStateArtifact is the v1 view of a campaign state bundle published by one
// forge generation of a ModelDeploymentForger.
//
// Main-resource operations proxy to the v1alpha1 resource. No writable status subresource is
// served on v1 because the next sandbox's state mount decision trusts status, which is guarded to
// the worker identity on v1alpha1; status is read through the main object.
//
// +genclient
// +genclient:noStatus
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
// +k8s:apireg-gen:resource:scope="Namespaced",categories=["gpustack"],shortName=["mdfsa"]
type ModelDeploymentForgerStateArtifact workercore.ModelDeploymentForgerStateArtifact

var _ runtime.Object = (*ModelDeploymentForgerStateArtifact)(nil)

// ModelDeploymentForgerStateArtifactList holds the list of ModelDeploymentForgerStateArtifacts.
//
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
type ModelDeploymentForgerStateArtifactList struct {
	meta.TypeMeta `json:",inline"`
	meta.ListMeta `json:"metadata,omitempty" protobuf:"bytes,1,opt,name=metadata"`

	Items []ModelDeploymentForgerStateArtifact `json:"items" protobuf:"bytes,2,rep,name=items"`
}

var _ runtime.Object = (*ModelDeploymentForgerStateArtifactList)(nil)
