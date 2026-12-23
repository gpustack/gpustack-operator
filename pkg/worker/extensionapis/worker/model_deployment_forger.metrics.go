package worker

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	core "k8s.io/api/core/v1"
	kerrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apiserver/pkg/registry/rest"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"

	gpustack "gpustack.ai/gpustack/api/v1"
	worker "gpustack.ai/gpustack/api/worker/v1"
	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/extensionapi"
	"gpustack.ai/gpustack/pkg/utils/httpx"
	workerctrl "gpustack.ai/gpustack/pkg/worker/controllers/worker"
)

const (
	modelDeploymentForgerMetricsTimeout    = 8 * time.Second
	modelDeploymentForgerScrapeTimeout     = 2 * time.Second
	modelDeploymentForgerMetricsPath       = workerctrl.ForgerLiveMetricsPath
	modelDeploymentForgerMinSnapshotMaxAge = 45 * time.Second
	modelDeploymentForgerHistorySourceRing = "ring_buffer"
)

// ModelDeploymentForgerMetricsHandler handles the read-only "metrics" subresource of
// v1.ModelDeploymentForger, combining persisted cumulative usage, SLO/canary status, and latest
// generation status with live progress and rolling ring-buffer history from the background poller
// (falling back to a bounded direct Pod scrape only when the snapshot is missing or stale).
type ModelDeploymentForgerMetricsHandler struct {
	extensionapi.GetOperation

	APIReader  ctrlcli.Reader
	HTTPClient *http.Client

	// Poller supplies warm immutable live snapshots and rolling history. When nil, the handler
	// falls back to workerctrl.DefaultModelDeploymentForgerPoller().
	Poller *workerctrl.ModelDeploymentForgerPoller

	// Now overrides time.Now for deterministic tests.
	Now func() time.Time

	// MetricsPort overrides ForgeSandboxMetricsPort (9095) when positive (used in unit tests).
	MetricsPort int
}

func newModelDeploymentForgerMetricsHandler(
	parent rest.Scoper,
	opts extensionapi.SetupOptions,
) *ModelDeploymentForgerMetricsHandler {
	h := &ModelDeploymentForgerMetricsHandler{
		APIReader: opts.Manager.GetAPIReader(),
		HTTPClient: &http.Client{
			Transport: httpx.Transport(httpx.TransportOptions().WithoutProxy()),
			Timeout:   modelDeploymentForgerScrapeTimeout,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
	h.GetOperation = extensionapi.WithSubResourceGet(parent, h)
	return h
}

var (
	_ rest.Storage = (*ModelDeploymentForgerMetricsHandler)(nil)
	_ rest.Getter  = (*ModelDeploymentForgerMetricsHandler)(nil)
)

func (h *ModelDeploymentForgerMetricsHandler) New() runtime.Object {
	return &worker.ModelDeploymentForgerMetrics{}
}

func (h *ModelDeploymentForgerMetricsHandler) Destroy() {}

func (h *ModelDeploymentForgerMetricsHandler) now() time.Time {
	if h.Now != nil {
		return h.Now().UTC()
	}
	return time.Now().UTC()
}

func (h *ModelDeploymentForgerMetricsHandler) pollerOrDefault() *workerctrl.ModelDeploymentForgerPoller {
	if h.Poller != nil {
		return h.Poller
	}
	return workerctrl.DefaultModelDeploymentForgerPoller()
}

func (h *ModelDeploymentForgerMetricsHandler) OnGet(
	ctx context.Context, key types.NamespacedName, _ ctrlcli.GetOptions,
) (runtime.Object, error) {
	ctx, cancel := context.WithTimeout(ctx, modelDeploymentForgerMetricsTimeout)
	defer cancel()

	mdf := &workercore.ModelDeploymentForger{}
	if err := h.APIReader.Get(ctx, key, mdf); err != nil {
		return nil, err
	}

	now := h.now()

	// Best-effort read of target ModelDeployment for modelName and forger-window canary progress.
	var md *workercore.ModelDeployment
	if targetName := strings.TrimSpace(mdf.Spec.TargetRef.Name); targetName != "" {
		candidate := &workercore.ModelDeployment{}
		if err := h.APIReader.Get(ctx, types.NamespacedName{Namespace: mdf.Namespace, Name: targetName}, candidate); err == nil {
			md = candidate
		}
	}

	poller := h.pollerOrDefault()
	var round *workerctrl.ForgerLiveRound
	maxSnapshotAge := modelDeploymentForgerMinSnapshotMaxAge
	if poller != nil {
		round = poller.Snapshot()
		if doubled := 2 * poller.Period(); doubled > maxSnapshotAge {
			maxSnapshotAge = doubled
		}
	}

	modelName := ""
	if md != nil {
		modelName = strings.TrimSpace(md.Spec.Model.Name)
	}

	var conditions []gpustack.Condition
	if len(mdf.Status.Conditions) > 0 {
		conditions = make([]gpustack.Condition, len(mdf.Status.Conditions))
		for i := range mdf.Status.Conditions {
			mdf.Status.Conditions[i].DeepCopyInto(&conditions[i])
		}
	}

	result := &worker.ModelDeploymentForgerMetrics{
		ObjectMeta: meta.ObjectMeta{
			Name:      mdf.Name,
			Namespace: mdf.Namespace,
		},
		TargetName: mdf.Spec.TargetRef.Name,
		ModelName:  modelName,
		Mode:       workerctrl.EffectiveForgerModeName(mdf),
		Suspend:    mdf.Spec.Suspend,
		Conditions: conditions,
		Usage:      mdf.Status.Usage.DeepCopy(),
		Timestamp:  meta.NewTime(now),
	}

	roles := workerctrl.EffectiveForgerRoleStatuses(mdf)
	roleMetrics := make([]worker.ModelDeploymentForgerRoleMetrics, len(roles))
	var wg sync.WaitGroup
	for i := range roles {
		rs := roles[i]
		roleSpec := workerctrl.FindForgerRoleSpec(mdf, rs.Name)
		histKey := workerctrl.ForgerHistoryKey{Namespace: mdf.Namespace, Forger: mdf.Name, Role: rs.Name}

		if result.ModelName == "" && round != nil {
			if rmMeta, ok := round.RoleMeta[histKey]; ok && rmMeta.ModelName != "" {
				result.ModelName = rmMeta.ModelName
			}
		}

		rm := worker.ModelDeploymentForgerRoleMetrics{
			Name:                   rs.Name,
			Phase:                  string(rs.Phase),
			ActiveGeneration:       rs.ActiveGeneration,
			ActiveKernelArtifact:   rs.ActiveKernelArtifact,
			PreviousKernelArtifact: rs.PreviousKernelArtifact,
			SLOState:               rs.SLOState.DeepCopy(),
			CanaryProgress:         workerctrl.ComputeForgerCanaryProgress(mdf, md, &rs, now),
		}
		if roleSpec != nil && roleSpec.SLO != nil {
			rm.SLOSpec = roleSpec.SLO.DeepCopy()
		}
		if len(rs.ObservedBottlenecks) > 0 {
			rm.ObservedBottlenecks = make([]workercore.ModelDeploymentForgerBottleneck, len(rs.ObservedBottlenecks))
			for k := range rs.ObservedBottlenecks {
				rs.ObservedBottlenecks[k].DeepCopyInto(&rm.ObservedBottlenecks[k])
			}
		}
		if len(rs.KernelDispatchByFormat) > 0 {
			rm.KernelDispatchByFormat = make([]workercore.ModelDeploymentForgerArtifactFormatDispatch, len(rs.KernelDispatchByFormat))
			for k := range rs.KernelDispatchByFormat {
				rs.KernelDispatchByFormat[k].DeepCopyInto(&rm.KernelDispatchByFormat[k])
			}
		}
		if len(rs.Generations) > 0 {
			rm.LastGeneration = rs.Generations[len(rs.Generations)-1].DeepCopy()
		}
		if round != nil {
			if obs := round.LiveSLO[histKey]; obs != nil && obs.SampleCount > 0 {
				workerctrl.OverlayForgerLiveSLOIntoState(&rm.SLOState, obs)
			}
			if hist := round.Histories[histKey]; len(hist) > 0 {
				copied := make([]worker.ModelDeploymentForgerHistorySample, len(hist))
				for k := range hist {
					hist[k].DeepCopyInto(&copied[k])
				}
				rm.HistorySource = modelDeploymentForgerHistorySourceRing
				rm.History = copied
			}
		}
		roleMetrics[i] = rm

		if rs.Phase == workercore.ModelDeploymentForgerRolePhaseForging &&
			rs.ActiveSandbox != nil && strings.TrimSpace(rs.ActiveSandbox.PodName) != "" {
			if cached := reusablePollerLiveSandbox(round, histKey, rs.ActiveSandbox, now, maxSnapshotAge); cached != nil {
				roleMetrics[i].LiveSandbox = cached.DeepCopy()
			} else {
				sb := rs.ActiveSandbox.DeepCopy()
				wg.Add(1)
				go func(idx int, activeSB *workercore.ModelDeploymentForgerSandboxStatus) {
					defer wg.Done()
					roleMetrics[idx].LiveSandbox = h.scrapeSandboxMetrics(ctx, mdf, activeSB)
				}(i, sb)
			}
		}
	}
	wg.Wait()

	for i := range roles {
		rs := roles[i]
		roleSpec := workerctrl.FindForgerRoleSpec(mdf, rs.Name)
		roleMetrics[i].Attention = workerctrl.EvaluateForgerRoleAttention(mdf, roleSpec, &rs, roleMetrics[i].LiveSandbox, now)
	}

	result.Roles = roleMetrics
	return result, nil
}

func reusablePollerLiveSandbox(
	round *workerctrl.ForgerLiveRound,
	key workerctrl.ForgerHistoryKey,
	sb *workercore.ModelDeploymentForgerSandboxStatus,
	now time.Time,
	maxAge time.Duration,
) *worker.ModelDeploymentForgerLiveSandboxMetrics {
	if round == nil || sb == nil {
		return nil
	}
	if now.Sub(round.CollectedAt) > maxAge {
		return nil
	}
	entry := round.Sandboxes[key]
	if entry == nil || entry.Metrics == nil {
		return nil
	}
	if sb.PodUID != "" && entry.PodUID != sb.PodUID {
		return nil
	}
	if entry.Metrics.PodName != "" && entry.Metrics.PodName != sb.PodName {
		return nil
	}
	return entry.Metrics
}

func (h *ModelDeploymentForgerMetricsHandler) scrapeSandboxMetrics(
	ctx context.Context,
	mdf *workercore.ModelDeploymentForger,
	sb *workercore.ModelDeploymentForgerSandboxStatus,
) *worker.ModelDeploymentForgerLiveSandboxMetrics {
	out := &worker.ModelDeploymentForgerLiveSandboxMetrics{
		PodName:   sb.PodName,
		StartedAt: sb.StartedAt.DeepCopy(),
	}

	pod := &core.Pod{}
	if err := h.APIReader.Get(ctx, types.NamespacedName{Namespace: mdf.Namespace, Name: sb.PodName}, pod); err != nil {
		if kerrors.IsNotFound(err) {
			out.ScrapeError = "active sandbox Pod not found"
			return out
		}
		out.ScrapeError = fmt.Sprintf("read sandbox Pod: %v", err)
		return out
	}

	return workerctrl.ScrapeSandboxPodMetrics(ctx, h.HTTPClient, sb, pod, h.MetricsPort)
}
