package worker

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	core "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apiserver/pkg/registry/rest"
	klog "k8s.io/klog/v2"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"

	worker "gpustack.ai/gpustack/api/worker/v1"
	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/device"
	"gpustack.ai/gpustack/pkg/devicemanager"
	"gpustack.ai/gpustack/pkg/deviceplugin"
	"gpustack.ai/gpustack/pkg/extensionapi"
	"gpustack.ai/gpustack/pkg/utils/ctrlclix"
	"gpustack.ai/gpustack/pkg/utils/json"
	"gpustack.ai/gpustack/pkg/worker/kuberess"
)

const (
	// _DevicesTopologyTimeout bounds the whole topology request, including the
	// Devices lookup, pod listing, and parallel device manager snapshot fetches.
	_DevicesTopologyTimeout = 10 * time.Second

	// _TopologySnapshotMaxBytes bounds one device manager topology snapshot body.
	_TopologySnapshotMaxBytes = 4 << 20
)

var topologyLogger = klog.Background().WithName("devices-topology")

// DevicesTopologyHandler handles the cluster-scoped read-only "topology"
// subresource of v1.Devices objects.
type DevicesTopologyHandler struct {
	extensionapi.GetOperation

	APIReader ctrlcli.Reader

	// fetchSnapshot overrides HTTPS snapshot retrieval in unit tests when set.
	fetchSnapshot func(ctx context.Context, url string) (*devicemanager.TopologySnapshot, error)
}

func newDevicesTopologyHandler(parent rest.Scoper, opts extensionapi.SetupOptions) *DevicesTopologyHandler {
	h := &DevicesTopologyHandler{
		APIReader: opts.Manager.GetAPIReader(),
	}

	// As storage.
	h.GetOperation = extensionapi.WithSubResourceGet(parent, h)

	return h
}

var (
	_ rest.Storage = (*DevicesTopologyHandler)(nil)
	_ rest.Getter  = (*DevicesTopologyHandler)(nil)
)

func (h *DevicesTopologyHandler) New() runtime.Object {
	return &worker.DevicesTopology{}
}

func (h *DevicesTopologyHandler) Destroy() {
}

func (h *DevicesTopologyHandler) OnGet(
	ctx context.Context,
	key types.NamespacedName,
	_ ctrlcli.GetOptions,
) (runtime.Object, error) {
	ctx, cancel := context.WithTimeout(ctx, _DevicesTopologyTimeout)
	defer cancel()

	// Verify the target cluster-scoped Devices object exists before proxying.
	devObj := &workercore.Devices{}
	if err := h.APIReader.Get(ctx, key, devObj, ctrlclix.WithoutQuorum); err != nil {
		return nil, err
	}

	pods, err := h.listNodeDeviceManagerPods(ctx, devObj.Name)
	if err != nil {
		return nil, kerrors.NewServiceUnavailable(err.Error())
	}

	selected := selectDeviceManagerPodsForTopology(pods)
	if len(selected) == 0 {
		return mergeTopologySnapshots(devObj, nil), nil
	}

	fetcher := h.fetchSnapshot
	if fetcher == nil {
		fetcher = fetchTopologySnapshot
	}

	type fetchResult struct {
		manufacturer string
		podKey       types.NamespacedName
		snapshot     *devicemanager.TopologySnapshot
		err          error
	}

	results := make([]fetchResult, len(selected))
	var wg sync.WaitGroup
	for i := range selected {
		pod := selected[i]
		url := "https://" + net.JoinHostPort(pod.Status.PodIP, strconv.Itoa(deviceManagerSecurePortOf(pod))) +
			devicemanager.TopologySnapshotPath
		results[i].manufacturer = strings.TrimSpace(pod.Labels[deviceplugin.ManufacturerLabelKey])
		results[i].podKey = ctrlcli.ObjectKeyFromObject(pod)

		wg.Add(1)
		go func(idx int, targetURL string) {
			defer wg.Done()
			snap, ferr := fetcher(ctx, targetURL)
			results[idx].snapshot = snap
			results[idx].err = ferr
		}(i, url)
	}
	wg.Wait()

	snapshots := make([]*devicemanager.TopologySnapshot, 0, len(results))
	var lastErr error
	for i := range results {
		res := &results[i]
		if res.err != nil {
			lastErr = res.err
			topologyLogger.Error(res.err, "reading device manager topology snapshot",
				"node", devObj.Name, "manufacturer", res.manufacturer, "pod", res.podKey)
			continue
		}
		if res.snapshot != nil {
			snapshots = append(snapshots, res.snapshot)
		}
	}

	if len(snapshots) == 0 {
		if lastErr == nil {
			lastErr = fmt.Errorf("empty topology snapshot response")
		}
		return nil, kerrors.NewServiceUnavailable(
			fmt.Sprintf("failed to read topology snapshot from %d device manager pod(s) on node %s: %v",
				len(selected), devObj.Name, lastErr),
		)
	}

	return mergeTopologySnapshots(devObj, snapshots), nil
}

// listNodeDeviceManagerPods lists the device manager pods scheduled on nodeName
// in the system namespace via APIReader.
func (h *DevicesTopologyHandler) listNodeDeviceManagerPods(ctx context.Context, nodeName string) ([]core.Pod, error) {
	podList := &core.PodList{}
	err := h.APIReader.List(ctx, podList,
		ctrlcli.InNamespace(kuberess.SystemNamespaceName),
		ctrlcli.MatchingLabels{deviceplugin.ComponentLabelKey: deviceplugin.DeviceManagerComponent},
		ctrlcli.MatchingFieldsSelector{Selector: fields.OneTermEqualSelector("spec.nodeName", nodeName)},
		ctrlclix.WithoutQuorum,
		ctrlcli.UnsafeDisableDeepCopy,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to list device manager pods on node %s: %w", nodeName, err)
	}
	return podList.Items, nil
}

// selectDeviceManagerPodsForTopology filters pods to Ready, non-terminating
// pods with a non-empty PodIP, deduplicating to at most one pod per
// gpustack.ai/manufacturer label (including mock). When rolling updates expose
// overlapping Ready pods for one manufacturer, the newest CreationTimestamp
// wins, breaking ties lexicographically by pod name. Unlabeled pods are ignored
// whenever at least one labeled pod is Ready.
func selectDeviceManagerPodsForTopology(pods []core.Pod) []*core.Pod {
	byManufacturer := make(map[string]*core.Pod)
	var unlabeledWinner *core.Pod

	for i := range pods {
		pod := &pods[i]
		if pod.DeletionTimestamp != nil || pod.Status.PodIP == "" || !deviceplugin.IsPodReady(pod) {
			continue
		}

		manufacturer := strings.TrimSpace(pod.Labels[deviceplugin.ManufacturerLabelKey])
		if manufacturer == "" {
			if unlabeledWinner == nil || isPreferredDeviceManagerPod(pod, unlabeledWinner) {
				unlabeledWinner = pod
			}
			continue
		}

		if existing, ok := byManufacturer[manufacturer]; !ok || isPreferredDeviceManagerPod(pod, existing) {
			byManufacturer[manufacturer] = pod
		}
	}

	if len(byManufacturer) == 0 {
		if unlabeledWinner == nil {
			return nil
		}
		return []*core.Pod{unlabeledWinner}
	}

	manufacturers := make([]string, 0, len(byManufacturer))
	for m := range byManufacturer {
		manufacturers = append(manufacturers, m)
	}
	sort.Strings(manufacturers)

	selected := make([]*core.Pod, 0, len(manufacturers))
	for _, m := range manufacturers {
		selected = append(selected, byManufacturer[m])
	}
	return selected
}

func isPreferredDeviceManagerPod(candidate, current *core.Pod) bool {
	if !candidate.CreationTimestamp.Equal(&current.CreationTimestamp) {
		return candidate.CreationTimestamp.After(current.CreationTimestamp.Time)
	}
	return candidate.Name < current.Name
}

// fetchTopologySnapshot GETs and decodes one device manager topology snapshot
// within _TopologySnapshotMaxBytes.
func fetchTopologySnapshot(ctx context.Context, url string) (*devicemanager.TopologySnapshot, error) {
	token, err := deviceManagerSnapshotToken(ctx)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to create topology snapshot request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}

	resp, err := _monitorSnapshotClient.Do(req)
	if err != nil {
		return nil, err
	}
	limited := io.LimitReader(resp.Body, _TopologySnapshotMaxBytes+1)
	defer func() {
		_ = resp.Body.Close()
	}()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, limited)
		return nil, fmt.Errorf("unexpected status %s", resp.Status)
	}

	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, fmt.Errorf("failed to read topology snapshot: %w", err)
	}
	if int64(len(data)) > _TopologySnapshotMaxBytes {
		return nil, fmt.Errorf("topology snapshot exceeds maximum size of %d bytes", _TopologySnapshotMaxBytes)
	}

	snapshot := &devicemanager.TopologySnapshot{}
	if err := json.Unmarshal(data, snapshot); err != nil {
		return nil, fmt.Errorf("failed to decode topology snapshot: %w", err)
	}
	return snapshot, nil
}

type topologyRDMAPortKey struct {
	adapter string
	port    uint32
}

type topologyRDMAAffinityKey struct {
	devicePosition int32
	adapter        string
	port           uint32
}

// mergeTopologySnapshots merges one or more device manager topology snapshots
// into a deterministic DevicesTopology object.
func mergeTopologySnapshots(
	devObj *workercore.Devices,
	snapshots []*devicemanager.TopologySnapshot,
) *worker.DevicesTopology {
	var maxTS time.Time

	type topoCandidate struct {
		topo worker.DevicesManufacturerTopology
		affs []device.AcceleratorRDMAAffinity
		ts   time.Time
	}
	type portCandidate struct {
		port worker.DevicesRDMAPortInfo
		ts   time.Time
	}
	topoByMfr := make(map[string]topoCandidate)
	portByKey := make(map[topologyRDMAPortKey]portCandidate)
	orphanAffByMfr := make(map[string]map[topologyRDMAAffinityKey]worker.DevicesRDMAAffinity)

	for _, snap := range snapshots {
		if snap == nil {
			continue
		}
		if !snap.Timestamp.IsZero() && snap.Timestamp.After(maxTS) {
			maxTS = snap.Timestamp
		}

		snapAffs := make(map[string][]device.AcceleratorRDMAAffinity, len(snap.RDMAAffinities))
		for mfr, entries := range snap.RDMAAffinities {
			normMfr := strings.TrimSpace(mfr)
			if normMfr == "" || len(entries) == 0 {
				continue
			}
			snapAffs[normMfr] = entries
		}

		for i := range snap.Topologies {
			converted := convertManufacturerTopology(&snap.Topologies[i])
			mfr := converted.Manufacturer
			if mfr == "" {
				continue
			}
			existing, ok := topoByMfr[mfr]
			if !ok ||
				len(converted.Devices) > len(existing.topo.Devices) ||
				(len(converted.Devices) == len(existing.topo.Devices) && snap.Timestamp.After(existing.ts)) {
				topoByMfr[mfr] = topoCandidate{
					topo: converted,
					affs: snapAffs[mfr],
					ts:   snap.Timestamp,
				}
			}
		}

		for i := range snap.RDMAPorts {
			converted := convertRDMAPortInfo(&snap.RDMAPorts[i])
			if converted.Adapter == "" {
				continue
			}
			k := topologyRDMAPortKey{adapter: converted.Adapter, port: converted.Port}
			existing, ok := portByKey[k]
			switch {
			case !ok:
				portByKey[k] = portCandidate{port: converted, ts: snap.Timestamp}
			case snap.Timestamp.After(existing.ts):
				backfillStaticRDMAPortFields(&converted, &existing.port)
				portByKey[k] = portCandidate{port: converted, ts: snap.Timestamp}
			case existing.ts.After(snap.Timestamp):
				updated := existing.port
				backfillStaticRDMAPortFields(&updated, &converted)
				portByKey[k] = portCandidate{port: updated, ts: existing.ts}
			case rdmaPortInfoRichness(&converted) > rdmaPortInfoRichness(&existing.port):
				backfillStaticRDMAPortFields(&converted, &existing.port)
				portByKey[k] = portCandidate{port: converted, ts: snap.Timestamp}
			}
		}

		for normMfr, entries := range snapAffs {
			mfrEntries, ok := orphanAffByMfr[normMfr]
			if !ok {
				mfrEntries = make(map[topologyRDMAAffinityKey]worker.DevicesRDMAAffinity, len(entries))
				orphanAffByMfr[normMfr] = mfrEntries
			}
			for i := range entries {
				converted := convertRDMAAffinity(&entries[i])
				if converted.Adapter == "" {
					continue
				}
				k := topologyRDMAAffinityKey{
					devicePosition: converted.DevicePosition,
					adapter:        converted.Adapter,
					port:           converted.Port,
				}
				if existing, exists := mfrEntries[k]; !exists ||
					(existing.Distance == int32(device.TopologyDistanceUnknown) &&
						converted.Distance != int32(device.TopologyDistanceUnknown)) {
					mfrEntries[k] = converted
				}
			}
		}
	}

	affByMfr := make(map[string]map[topologyRDMAAffinityKey]worker.DevicesRDMAAffinity, len(orphanAffByMfr))
	for mfr, entries := range orphanAffByMfr {
		if _, hasTopo := topoByMfr[mfr]; hasTopo {
			continue
		}
		affByMfr[mfr] = entries
	}
	for mfr, cand := range topoByMfr {
		if len(cand.affs) == 0 {
			continue
		}
		mfrEntries := make(map[topologyRDMAAffinityKey]worker.DevicesRDMAAffinity, len(cand.affs))
		for i := range cand.affs {
			converted := convertRDMAAffinity(&cand.affs[i])
			if converted.Adapter == "" {
				continue
			}
			k := topologyRDMAAffinityKey{
				devicePosition: converted.DevicePosition,
				adapter:        converted.Adapter,
				port:           converted.Port,
			}
			mfrEntries[k] = converted
		}
		if len(mfrEntries) > 0 {
			affByMfr[mfr] = mfrEntries
		}
	}

	ts := meta.Now()
	if !maxTS.IsZero() {
		ts = meta.NewTime(maxTS.UTC())
	}

	var topologies []worker.DevicesManufacturerTopology
	if len(topoByMfr) > 0 {
		mfrs := make([]string, 0, len(topoByMfr))
		for mfr := range topoByMfr {
			mfrs = append(mfrs, mfr)
		}
		sort.Strings(mfrs)
		topologies = make([]worker.DevicesManufacturerTopology, 0, len(mfrs))
		for _, mfr := range mfrs {
			topologies = append(topologies, topoByMfr[mfr].topo)
		}
	}

	var rdmaPorts []worker.DevicesRDMAPortInfo
	if len(portByKey) > 0 {
		rdmaPorts = make([]worker.DevicesRDMAPortInfo, 0, len(portByKey))
		for _, cand := range portByKey {
			rdmaPorts = append(rdmaPorts, cand.port)
		}
		sort.Slice(rdmaPorts, func(i, j int) bool {
			if rdmaPorts[i].Adapter != rdmaPorts[j].Adapter {
				return rdmaPorts[i].Adapter < rdmaPorts[j].Adapter
			}
			return rdmaPorts[i].Port < rdmaPorts[j].Port
		})
	}

	var rdmaAffinities []worker.DevicesManufacturerRDMAAffinity
	if len(affByMfr) > 0 {
		mfrs := make([]string, 0, len(affByMfr))
		for mfr, entries := range affByMfr {
			if len(entries) > 0 {
				mfrs = append(mfrs, mfr)
			}
		}
		sort.Strings(mfrs)
		if len(mfrs) > 0 {
			rdmaAffinities = make([]worker.DevicesManufacturerRDMAAffinity, 0, len(mfrs))
			for _, mfr := range mfrs {
				entryMap := affByMfr[mfr]
				entries := make([]worker.DevicesRDMAAffinity, 0, len(entryMap))
				for _, e := range entryMap {
					entries = append(entries, e)
				}
				sort.Slice(entries, func(i, j int) bool {
					if entries[i].DevicePosition != entries[j].DevicePosition {
						return entries[i].DevicePosition < entries[j].DevicePosition
					}
					if entries[i].Adapter != entries[j].Adapter {
						return entries[i].Adapter < entries[j].Adapter
					}
					return entries[i].Port < entries[j].Port
				})
				rdmaAffinities = append(rdmaAffinities, worker.DevicesManufacturerRDMAAffinity{
					Manufacturer: mfr,
					Entries:      entries,
				})
			}
		}
	}

	return &worker.DevicesTopology{
		ObjectMeta: meta.ObjectMeta{
			Name: devObj.Name,
			UID:  devObj.UID,
		},
		Timestamp:      ts,
		Topologies:     topologies,
		RDMAPorts:      rdmaPorts,
		RDMAAffinities: rdmaAffinities,
	}
}

func convertManufacturerTopology(in *device.NormalizedTopology) worker.DevicesManufacturerTopology {
	out := worker.DevicesManufacturerTopology{
		Manufacturer: strings.TrimSpace(in.Manufacturer),
	}

	if len(in.Devices) > 0 {
		out.Devices = make([]worker.DevicesTopologyDevice, len(in.Devices))
		for i := range in.Devices {
			d := &in.Devices[i]
			out.Devices[i] = worker.DevicesTopologyDevice{
				Index:            d.Index,
				BDF:              d.BDF,
				UUID:             d.UUID,
				ParentUUID:       d.ParentUUID,
				Name:             d.Name,
				CPUAffinity:      d.CPUAffinity,
				NUMAAffinity:     d.NUMAAffinity,
				LinksCount:       cloneUint32Ptr(d.LinksCount),
				LinksActiveCount: cloneUint32Ptr(d.LinksActiveCount),
				Degraded:         d.Degraded,
			}
		}
	}

	if len(in.Distances) > 0 {
		out.Distances = make([]worker.TopologyDistanceRow, len(in.Distances))
		for i := range in.Distances {
			row := make([]int32, len(in.Distances[i]))
			for j := range in.Distances[i] {
				row[j] = int32(in.Distances[i][j])
			}
			out.Distances[i] = worker.TopologyDistanceRow{Values: row}
		}
	}

	if len(in.Tiers) > 0 {
		out.Tiers = make([]worker.TopologyStringRow, len(in.Tiers))
		for i := range in.Tiers {
			row := make([]string, len(in.Tiers[i]))
			for j := range in.Tiers[i] {
				row[j] = string(in.Tiers[i][j])
			}
			out.Tiers[i] = worker.TopologyStringRow{Values: row}
		}
	}

	if len(in.Labels) > 0 {
		out.Labels = make([]worker.TopologyStringRow, len(in.Labels))
		for i := range in.Labels {
			out.Labels[i] = worker.TopologyStringRow{Values: slices.Clone(in.Labels[i])}
		}
	}

	if len(in.CrossCPUPairs) > 0 {
		out.CrossCPUPairs = make([]worker.TopologyDevicePair, len(in.CrossCPUPairs))
		for i, pair := range in.CrossCPUPairs {
			out.CrossCPUPairs[i] = worker.TopologyDevicePair{
				Left:  int32(pair[0]),
				Right: int32(pair[1]),
			}
		}
	}

	if len(in.DegradedPairs) > 0 {
		out.DegradedPairs = make([]worker.TopologyDevicePair, len(in.DegradedPairs))
		for i, pair := range in.DegradedPairs {
			out.DegradedPairs[i] = worker.TopologyDevicePair{
				Left:  int32(pair[0]),
				Right: int32(pair[1]),
			}
		}
	}

	return out
}

func convertRDMAPortInfo(in *device.RDMAPortInfo) worker.DevicesRDMAPortInfo {
	return worker.DevicesRDMAPortInfo{
		Adapter:           strings.TrimSpace(in.Adapter),
		Port:              in.Port,
		Bus:               string(in.Bus),
		AllocationUnit:    in.AllocationUnit,
		LinkLayer:         in.LinkLayer,
		State:             in.State,
		StateCode:         in.StateCode,
		PhysState:         in.PhysState,
		RateGbps:          cloneFloat64Ptr(in.RateGbps),
		Netdev:            in.Netdev,
		PCIBDF:            in.PCIBDF,
		NUMANode:          cloneInt32Ptr(in.NUMANode),
		SupportedCounters: slices.Clone(in.SupportedCounters),
	}
}

func convertRDMAAffinity(in *device.AcceleratorRDMAAffinity) worker.DevicesRDMAAffinity {
	return worker.DevicesRDMAAffinity{
		DevicePosition: int32(in.DevicePosition),
		DeviceIndex:    in.DeviceIndex,
		Adapter:        strings.TrimSpace(in.Adapter),
		Port:           in.Port,
		Distance:       int32(in.Distance),
		Tier:           string(in.Tier),
		Label:          in.Label,
	}
}

func backfillStaticRDMAPortFields(dst, src *worker.DevicesRDMAPortInfo) {
	if dst.Bus == "" {
		dst.Bus = src.Bus
	}
	if dst.AllocationUnit == "" {
		dst.AllocationUnit = src.AllocationUnit
	}
	if dst.LinkLayer == "" {
		dst.LinkLayer = src.LinkLayer
	}
	if dst.Netdev == "" {
		dst.Netdev = src.Netdev
	}
	if dst.PCIBDF == "" {
		dst.PCIBDF = src.PCIBDF
	}
	if dst.NUMANode == nil && src.NUMANode != nil {
		dst.NUMANode = cloneInt32Ptr(src.NUMANode)
	}
}

func rdmaPortInfoRichness(p *worker.DevicesRDMAPortInfo) int {
	score := len(p.SupportedCounters)
	if p.Bus != "" {
		score++
	}
	if p.AllocationUnit != "" {
		score++
	}
	if p.LinkLayer != "" {
		score++
	}
	if p.State != "" {
		score++
	}
	if p.PhysState != "" {
		score++
	}
	if p.RateGbps != nil {
		score++
	}
	if p.Netdev != "" {
		score++
	}
	if p.PCIBDF != "" {
		score++
	}
	if p.NUMANode != nil {
		score++
	}
	return score
}

func cloneUint32Ptr(in *uint32) *uint32 {
	if in == nil {
		return nil
	}
	v := *in
	return &v
}

func cloneInt32Ptr(in *int32) *int32 {
	if in == nil {
		return nil
	}
	v := *in
	return &v
}

func cloneFloat64Ptr(in *float64) *float64 {
	if in == nil {
		return nil
	}
	v := *in
	return &v
}
