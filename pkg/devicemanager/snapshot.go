package devicemanager

import (
	"net/http"
	"time"

	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/devicemanager/detector"
	"gpustack.ai/gpustack/pkg/utils/httpx"
)

const (
	// MonitorSnapshotPath is the webserver path that serves the latest accelerator monitor snapshot.
	MonitorSnapshotPath = "/monitor/snapshot"

	// SnapshotAudience is the projected ServiceAccount token audience required by the
	// device-manager snapshot endpoints (/monitor/snapshot and /topology/snapshot).
	SnapshotAudience = "gpustack-device-manager"

	// SnapshotTokenFile is the mounted projected ServiceAccount token path carrying SnapshotAudience.
	SnapshotTokenFile = "/var/run/secrets/gpustack-device-manager/token"
)

// MonitorSnapshot is the JSON envelope served at MonitorSnapshotPath: the latest accelerator
// metrics sample plus the time the device manager stored it.
type MonitorSnapshot = detector.MonitorSnapshot

// newMonitorSnapshotHandler returns a read-only GET handler that serves the latest accelerator
// monitor snapshot as JSON. Before the first monitor tick it answers 200 with an empty group list
// (and a zero timestamp) rather than 204, so consumers always parse the same envelope.
func newMonitorSnapshotHandler(snapshot func() *MonitorSnapshot) http.Handler {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			httpx.Error(w, http.StatusMethodNotAllowed)
			return
		}

		resp := MonitorSnapshot{
			Groups: device.MetricsGroupList{},
		}
		if s := snapshot(); s != nil {
			resp = *s
			if resp.Groups == nil {
				resp.Groups = device.MetricsGroupList{}
			}
		}
		httpx.PureJSON(w, http.StatusOK, resp)
	})
	return http.TimeoutHandler(h, 5*time.Second, "monitor snapshot timed out")
}
