package worker

import (
	"context"
	stdjson "encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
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

	worker "gpustack.ai/gpustack/api/worker/v1"
	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/extensionapi"
	"gpustack.ai/gpustack/pkg/modelforger"
	"gpustack.ai/gpustack/pkg/modelstore"
	"gpustack.ai/gpustack/pkg/utils/httpx"
	"gpustack.ai/gpustack/pkg/utils/json"
)

const (
	modelDeploymentForgerMetricsTimeout  = 8 * time.Second
	modelDeploymentForgerScrapeTimeout   = 2 * time.Second
	modelDeploymentForgerMetricsMaxBytes = 1 << 20
	modelDeploymentForgerMetricsPath     = "/metrics?format=json"
)

// ModelDeploymentForgerMetricsHandler handles the read-only "metrics" subresource of
// v1.ModelDeploymentForger, combining persisted cumulative usage and latest generation status
// with live progress scraped from any active ForgeSandbox Pod on port 9095.
type ModelDeploymentForgerMetricsHandler struct {
	extensionapi.GetOperation

	APIReader  ctrlcli.Reader
	HTTPClient *http.Client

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

func (h *ModelDeploymentForgerMetricsHandler) OnGet(
	ctx context.Context, key types.NamespacedName, _ ctrlcli.GetOptions,
) (runtime.Object, error) {
	ctx, cancel := context.WithTimeout(ctx, modelDeploymentForgerMetricsTimeout)
	defer cancel()

	mdf := &workercore.ModelDeploymentForger{}
	if err := h.APIReader.Get(ctx, key, mdf); err != nil {
		return nil, err
	}

	result := &worker.ModelDeploymentForgerMetrics{
		ObjectMeta: meta.ObjectMeta{
			Name:      mdf.Name,
			Namespace: mdf.Namespace,
		},
		TargetName: mdf.Spec.TargetRef.Name,
		Usage:      mdf.Status.Usage.DeepCopy(),
		Timestamp:  meta.NewTime(time.Now()),
	}

	roles := mdf.Status.Roles
	if len(roles) == 0 && len(mdf.Spec.Roles) > 0 {
		roles = make([]workercore.ModelDeploymentForgerRoleStatus, len(mdf.Spec.Roles))
		for i := range mdf.Spec.Roles {
			roles[i] = workercore.ModelDeploymentForgerRoleStatus{
				Name:  mdf.Spec.Roles[i].Name,
				Phase: workercore.ModelDeploymentForgerRolePhaseIdle,
			}
		}
	}

	roleMetrics := make([]worker.ModelDeploymentForgerRoleMetrics, len(roles))
	var wg sync.WaitGroup
	for i := range roles {
		rs := roles[i]
		rm := worker.ModelDeploymentForgerRoleMetrics{
			Name:             rs.Name,
			Phase:            string(rs.Phase),
			ActiveGeneration: rs.ActiveGeneration,
		}
		if len(rs.Generations) > 0 {
			rm.LastGeneration = rs.Generations[len(rs.Generations)-1].DeepCopy()
		}
		roleMetrics[i] = rm

		if rs.ActiveSandbox != nil && strings.TrimSpace(rs.ActiveSandbox.PodName) != "" {
			sb := rs.ActiveSandbox.DeepCopy()
			wg.Add(1)
			go func(idx int, activeSB *workercore.ModelDeploymentForgerSandboxStatus) {
				defer wg.Done()
				roleMetrics[idx].LiveSandbox = h.scrapeSandboxMetrics(ctx, mdf, activeSB)
			}(i, sb)
		}
	}
	wg.Wait()

	result.Roles = roleMetrics
	return result, nil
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

	if sb.PodUID != "" && string(pod.UID) != sb.PodUID {
		out.ScrapeError = "sandbox Pod UID mismatch"
		return out
	}

	podIP := strings.TrimSpace(pod.Status.PodIP)
	out.PodIP = podIP
	if podIP == "" {
		out.ScrapeError = "sandbox Pod has no PodIP assigned yet"
		return out
	}
	if pod.Status.Phase == core.PodSucceeded || pod.Status.Phase == core.PodFailed {
		out.ScrapeError = fmt.Sprintf("sandbox Pod is %s", pod.Status.Phase)
		return out
	}

	port := h.sandboxMetricsPortOf(pod)
	endpoint := "http://" + net.JoinHostPort(podIP, strconv.Itoa(port)) + modelDeploymentForgerMetricsPath
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		out.ScrapeError = fmt.Sprintf("build scrape request: %v", err)
		return out
	}
	req.Header.Set("Accept", "application/json")

	client := h.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: modelDeploymentForgerScrapeTimeout}
	}
	resp, err := client.Do(req)
	if err != nil {
		out.ScrapeError = fmt.Sprintf("scrape sandbox metrics: %v", err)
		return out
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		out.ScrapeError = fmt.Sprintf("sandbox metrics endpoint returned HTTP %d", resp.StatusCode)
		return out
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, modelDeploymentForgerMetricsMaxBytes+1))
	if err != nil {
		out.ScrapeError = fmt.Sprintf("read sandbox metrics response: %v", err)
		return out
	}
	if len(body) > modelDeploymentForgerMetricsMaxBytes {
		out.ScrapeError = "sandbox metrics payload exceeds size limit"
		return out
	}

	if err := decodeLiveSandboxMetricsPayload(body, out); err != nil {
		out.ScrapeError = fmt.Sprintf("decode sandbox metrics: %v", err)
		return out
	}
	return out
}

func (h *ModelDeploymentForgerMetricsHandler) sandboxMetricsPortOf(pod *core.Pod) int {
	if h.MetricsPort > 0 {
		return h.MetricsPort
	}
	for i := range pod.Spec.InitContainers {
		c := &pod.Spec.InitContainers[i]
		if c.Name != modelforger.RunnerContainerName {
			continue
		}
		for j := range c.Ports {
			if c.Ports[j].Name == modelforger.ForgeSandboxMetricsPortName && c.Ports[j].ContainerPort > 0 {
				return int(c.Ports[j].ContainerPort)
			}
		}
	}
	for i := range pod.Spec.Containers {
		for j := range pod.Spec.Containers[i].Ports {
			if pod.Spec.Containers[i].Ports[j].Name == modelforger.ForgeSandboxMetricsPortName &&
				pod.Spec.Containers[i].Ports[j].ContainerPort > 0 {
				return int(pod.Spec.Containers[i].Ports[j].ContainerPort)
			}
		}
	}
	return int(modelforger.ForgeSandboxMetricsPort)
}

type rawLiveSandboxDecision struct {
	Mode       string `json:"mode,omitempty"`
	Calls      int64  `json:"calls,omitempty"`
	Fallbacks  int64  `json:"fallbacks,omitempty"`
	LastAction string `json:"lastAction,omitempty"`
}

type rawLiveSandboxMetrics struct {
	Active              *bool                   `json:"active,omitempty"`
	RunnerPhase         string                  `json:"runnerPhase,omitempty"`
	Phase               string                  `json:"phase,omitempty"`
	Generation          int64                   `json:"generation,omitempty"`
	MaxGenerations      int64                   `json:"maxGenerations,omitempty"`
	ActiveKernelKey     string                  `json:"activeKernelKey,omitempty"`
	CandidatesEvaluated int64                   `json:"candidatesEvaluated,omitempty"`
	CandidatesPassed    int64                   `json:"candidatesPassed,omitempty"`
	BestSpeedupByKey    map[string]any          `json:"bestSpeedupByKey,omitempty"`
	DecisionMode        string                  `json:"decisionMode,omitempty"`
	DecisionCalls       int64                   `json:"decisionCalls,omitempty"`
	DecisionFallbacks   int64                   `json:"decisionFallbacks,omitempty"`
	DecisionLastAction  string                  `json:"decisionLastAction,omitempty"`
	Decision            *rawLiveSandboxDecision `json:"decision,omitempty"`
	Usage               stdjson.RawMessage      `json:"usage,omitempty"`
	StartedAt           any                     `json:"startedAt,omitempty"`
	UpdatedAt           any                     `json:"updatedAt,omitempty"`
}

func decodeLiveSandboxMetricsPayload(
	body []byte,
	out *worker.ModelDeploymentForgerLiveSandboxMetrics,
) error {
	var raw rawLiveSandboxMetrics
	if err := json.Unmarshal(body, &raw); err != nil {
		return err
	}

	if raw.Active != nil {
		out.Active = *raw.Active
	} else {
		out.Active = true
	}

	out.RunnerPhase = strings.TrimSpace(raw.RunnerPhase)
	if out.RunnerPhase == "" {
		out.RunnerPhase = strings.TrimSpace(raw.Phase)
	}
	out.Generation = max(raw.Generation, 0)
	out.MaxGenerations = max(raw.MaxGenerations, 0)
	out.ActiveKernelKey = strings.TrimSpace(raw.ActiveKernelKey)
	out.CandidatesEvaluated = max(raw.CandidatesEvaluated, 0)
	out.CandidatesPassed = max(raw.CandidatesPassed, 0)

	if len(raw.BestSpeedupByKey) > 0 {
		best := make(map[string]string, len(raw.BestSpeedupByKey))
		for k, v := range raw.BestSpeedupByKey {
			key := strings.TrimSpace(k)
			if key == "" || v == nil {
				continue
			}
			switch tv := v.(type) {
			case string:
				if trimmed := strings.TrimSpace(tv); trimmed != "" {
					best[key] = trimmed
				}
			case float64:
				best[key] = strconv.FormatFloat(tv, 'f', -1, 64)
			case int64:
				best[key] = strconv.FormatInt(tv, 10)
			default:
				if s := strings.TrimSpace(fmt.Sprint(v)); s != "" {
					best[key] = s
				}
			}
		}
		if len(best) > 0 {
			out.BestSpeedupByKey = best
		}
	}

	out.DecisionMode = strings.TrimSpace(raw.DecisionMode)
	out.DecisionCalls = max(raw.DecisionCalls, 0)
	out.DecisionFallbacks = max(raw.DecisionFallbacks, 0)
	out.DecisionLastAction = strings.TrimSpace(raw.DecisionLastAction)
	if raw.Decision != nil {
		if out.DecisionMode == "" {
			out.DecisionMode = strings.TrimSpace(raw.Decision.Mode)
		}
		if out.DecisionCalls == 0 && raw.Decision.Calls > 0 {
			out.DecisionCalls = raw.Decision.Calls
		}
		if out.DecisionFallbacks == 0 && raw.Decision.Fallbacks > 0 {
			out.DecisionFallbacks = raw.Decision.Fallbacks
		}
		if out.DecisionLastAction == "" {
			out.DecisionLastAction = strings.TrimSpace(raw.Decision.LastAction)
		}
	}

	if len(raw.Usage) > 0 {
		if parsed, ok := modelstore.ParseIngestUsageSummary(raw.Usage); ok {
			out.Usage = liveGenerationUsageFromIngest(parsed)
		}
	}
	if ts := parseFlexibleMetaTime(raw.StartedAt); ts != nil {
		out.StartedAt = ts
	}
	if ts := parseFlexibleMetaTime(raw.UpdatedAt); ts != nil {
		out.UpdatedAt = ts
	}
	return nil
}

func liveGenerationUsageFromIngest(
	u *modelstore.IngestUsageSummary,
) *workercore.ModelDeploymentForgerGenerationUsage {
	if u == nil || !u.HasData() {
		return nil
	}
	out := &workercore.ModelDeploymentForgerGenerationUsage{
		TokenBudget:        u.TokenBudget,
		WallTimeBudgetMs:   u.WallTimeBudgetMs,
		InputTokens:        u.InputTokens,
		OutputTokens:       u.OutputTokens,
		ReasoningTokens:    u.ReasoningTokens,
		CachedTokens:       modelstore.CloneOptionalNonNegativeInt64(u.CachedTokens),
		TotalTokens:        u.TotalTokens,
		ModelCalls:         u.ModelCalls,
		CostMicrousd:       u.CostMicrousd,
		WallTimeMs:         u.WallTimeMs,
		LLMDurationMs:      u.LLMDurationMs,
		EvalDurationMs:     u.EvalDurationMs,
		DecisionDurationMs: u.DecisionDurationMs,
		Completeness:       u.Completeness,
	}
	if len(u.ByModel) > 0 {
		norm := modelstore.NormalizeIngestModelUsageList(u.ByModel)
		if len(norm) > 0 {
			out.ByModel = make([]workercore.ModelDeploymentForgerModelUsage, len(norm))
			for i := range norm {
				out.ByModel[i] = workercore.ModelDeploymentForgerModelUsage{
					Model:           norm[i].Model,
					InputTokens:     norm[i].InputTokens,
					OutputTokens:    norm[i].OutputTokens,
					ReasoningTokens: norm[i].ReasoningTokens,
					CachedTokens:    modelstore.CloneOptionalNonNegativeInt64(norm[i].CachedTokens),
					TotalTokens:     norm[i].TotalTokens,
					ModelCalls:      norm[i].ModelCalls,
					CostMicrousd:    norm[i].CostMicrousd,
					DurationMs:      norm[i].DurationMs,
				}
			}
		}
	}
	return out
}

func parseFlexibleMetaTime(v any) *meta.Time {
	switch tv := v.(type) {
	case string:
		s := strings.TrimSpace(tv)
		if s == "" {
			return nil
		}
		if t, err := time.Parse(time.RFC3339Nano, s); err == nil {
			mt := meta.NewTime(t.UTC())
			return &mt
		}
		if t, err := time.Parse(time.RFC3339, s); err == nil {
			mt := meta.NewTime(t.UTC())
			return &mt
		}
	case float64:
		if tv <= 0 {
			return nil
		}
		// Treat values >= 1e11 as Unix milliseconds; smaller positive values as Unix seconds.
		if tv >= 1e11 {
			mt := meta.NewTime(time.UnixMilli(int64(tv)).UTC())
			return &mt
		}
		mt := meta.NewTime(time.Unix(int64(tv), 0).UTC())
		return &mt
	}
	return nil
}
