package deviceplugin

import (
	klog "k8s.io/klog/v2"

	"gpustack.ai/gpustack/pkg/utils/hostfs"
)

// OpenHostRoot opens the optional read-only host root filesystem for device-plugin
// host-file mounts, logging and returning nil when hostRoot is unset or unavailable.
func OpenHostRoot(logger klog.Logger, hostRoot, skippedFeature string) *hostfs.ReadOnlyHostFS {
	if hostRoot == "" {
		logger.V(4).Info("host root unset, skipping " + skippedFeature)
		return nil
	}
	hfs, err := hostfs.OpenHostRoot(hostRoot)
	if err != nil {
		logger.Info("host root unavailable, skipping "+skippedFeature,
			"hostRoot", hostRoot, "error", err)
		return nil
	}
	return hfs
}
