package v1

import (
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
)

const (
	// ModelKernelArtifactSourceFormatText streams human-readable plain-text kernel sources.
	ModelKernelArtifactSourceFormatText = "text"
	// ModelKernelArtifactSourceFormatTarGz streams a deterministic .tar.gz bundle containing
	// sources/, LICENSE, and dispatch-manifest.json.
	ModelKernelArtifactSourceFormatTarGz = "tar.gz"
)

// ModelKernelArtifactSourceObject is the subresource of ModelKernelArtifact for streaming
// verified kernel source files.
//
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
type ModelKernelArtifactSourceObject struct {
	meta.TypeMeta   `json:",inline"`
	meta.ObjectMeta `json:"metadata,omitempty" protobuf:"bytes,1,opt,name=metadata"`
}

var _ runtime.Object = (*ModelKernelArtifactSourceObject)(nil)

// ModelKernelArtifactSourceOptions is the query options of the ModelKernelArtifact source
// subresource.
//
// +k8s:conversion-gen:explicit-from=net/url.Values
// +k8s:deepcopy-gen:interfaces=k8s.io/apimachinery/pkg/runtime.Object
type ModelKernelArtifactSourceOptions struct {
	meta.TypeMeta `json:",inline"`

	// Format selects the output representation: "text" (default, text/plain) or "tar.gz"
	// (application/gzip archive containing sources/, LICENSE, and dispatch-manifest.json).
	Format string `json:"format,omitempty" protobuf:"bytes,1,opt,name=format"`

	// KernelKey optionally filters the output to one canonical single-GPU LocalKernelKey.
	KernelKey string `json:"kernelKey,omitempty" protobuf:"bytes,2,opt,name=kernelKey"`
}

var _ runtime.Object = (*ModelKernelArtifactSourceOptions)(nil)

func (ModelKernelArtifactSourceOptions) SwaggerDoc() map[string]string {
	return map[string]string{
		"": "ModelKernelArtifactSourceOptions is the query options of the ModelKernelArtifact source subresource.",
		"format": "Format selects the output representation: \"text\" (default, text/plain) or \"tar.gz\" " +
			"(application/gzip archive containing sources/, LICENSE, and dispatch-manifest.json).",
		"kernelKey": "KernelKey optionally filters the output to one canonical single-GPU LocalKernelKey.",
	}
}
