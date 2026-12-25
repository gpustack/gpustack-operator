package devicemanager

import (
	"net/http"
	"time"

	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/devicemanager/detector"
	"gpustack.ai/gpustack/pkg/utils/httpx"
)

// TopologySnapshotPath is the webserver path that serves the latest single-node topology snapshot.
const TopologySnapshotPath = "/topology/snapshot"

// TopologySnapshot is the JSON envelope served at TopologySnapshotPath: the latest normalized
// single-node accelerator topologies, physical RDMA port metadata, and per-manufacturer
// accelerator-to-RDMA-port affinities plus the time the device manager stored it.
type TopologySnapshot = detector.TopologySnapshot

// newTopologySnapshotHandler returns a read-only GET handler that serves the latest single-node
// topology snapshot as JSON. Before the first outer detect pass or when topology probing is
// disabled it answers 200 with an empty envelope (and a zero timestamp) rather than 204, so
// consumers always parse the same schema.
func newTopologySnapshotHandler(snapshot func() *TopologySnapshot) http.Handler {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			httpx.Error(w, http.StatusMethodNotAllowed)
			return
		}

		resp := TopologySnapshot{
			Topologies:     []device.NormalizedTopology{},
			RDMAPorts:      []device.RDMAPortInfo{},
			RDMAAffinities: map[string][]device.AcceleratorRDMAAffinity{},
		}
		if snapshot != nil {
			if s := snapshot(); s != nil {
				resp = *s
				if resp.Topologies == nil {
					resp.Topologies = []device.NormalizedTopology{}
				}
				if resp.RDMAPorts == nil {
					resp.RDMAPorts = []device.RDMAPortInfo{}
				}
				if resp.RDMAAffinities == nil {
					resp.RDMAAffinities = map[string][]device.AcceleratorRDMAAffinity{}
				}
			}
		}
		httpx.PureJSON(w, http.StatusOK, resp)
	})
	return http.TimeoutHandler(h, 5*time.Second, "topology snapshot timed out")
}
