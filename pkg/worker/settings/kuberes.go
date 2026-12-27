package settings

import (
	"context"

	"k8s.io/apimachinery/pkg/util/sets"

	"gpustack.ai/gpustack/pkg/kubeclients/kubernetes"
	"gpustack.ai/gpustack/pkg/system"
)

// ApplyImageModeDefaults adjusts setting defaults that depend on image-mode application switches
// when their backing environment variables were not explicitly declared.
func ApplyImageModeDefaults(disable, enable sets.Set[string]) {
	defVal := ModelArtifactRemoteDeliveryPrefer
	forceOverride := false

	// Chart mode (--disable-applications=*) owns the policy through the chart's env var.
	// In image mode, assert Disabled when model-transfer is not enabled and Prefer when
	// enabled so restarts toggling --enable-applications=model-transfer converge cleanly
	// without getting stuck on a previously seeded Secret value.
	if !disable.Has("*") {
		forceOverride = true
		if !enable.Has("model-transfer") || disable.Has("model-transfer") {
			defVal = ModelArtifactRemoteDeliveryDisabled
		}
	}

	if updated, ok := settings.SetDefaultIfUndeclared(
		ModelArtifactRemoteDeliveryPolicy.Name(),
		defVal,
		forceOverride,
	); ok {
		ModelArtifactRemoteDeliveryPolicy = updated
	}
}

// Initialize initializes Kubernetes resources for settings.
func Initialize(ctx context.Context, cli kubernetes.Interface) error {
	ApplyImageModeDefaults(system.DisableApplications.Get(), system.EnableApplications.Get())
	return settings.Initialize(ctx, cli)
}
