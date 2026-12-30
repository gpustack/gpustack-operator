package worker

import (
	"context"
	stdjson "encoding/json"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	core "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlcli "sigs.k8s.io/controller-runtime/pkg/client"
	ctrlmanager "sigs.k8s.io/controller-runtime/pkg/manager"

	worker "gpustack.ai/gpustack/api/worker/v1"
	workercore "gpustack.ai/gpustack/api/worker/v1alpha1"
	"gpustack.ai/gpustack/pkg/modelforger"
	"gpustack.ai/gpustack/pkg/modelkernelkey"
	"gpustack.ai/gpustack/pkg/modelstore"
	"gpustack.ai/gpustack/pkg/utils/datax"
	"gpustack.ai/gpustack/pkg/utils/httpx"
	"gpustack.ai/gpustack/pkg/utils/json"
	"gpustack.ai/gpustack/pkg/utils/waitx"
	"gpustack.ai/gpustack/pkg/worker/runtimecontrol"
	"gpustack.ai/gpustack/pkg/worker/scaling/priors"
)

const (
	// ForgerLiveMetricsPath is the read-only JSON endpoint served by forge-runner on port 9095.
	ForgerLiveMetricsPath = "/metrics?format=json"

	forgerPollerDefaultPeriod      = 15 * time.Second
	forgerPollerMinPeriod          = 5 * time.Second
	forgerPollerDefaultSLOInterval = 30 * time.Second
	forgerPollerLiveSLOMaxAge      = 3 * time.Minute
	forgerPollerScrapeTimeout      = 1500 * time.Millisecond
	forgerPollerMaxConcurrency     = 8
	forgerPollerMaxBodyBytes       = 1 << 20
	forgerHistoryRingCapacity      = 256
	forgerMaxLiveKBPacks           = 16
	forgerMaxLiveTargetKernels     = 32
	forgerMaxLiveRecentEvents      = 20
	forgerMaxAttentionItems        = 16
	forgerMaxSanitizedReasonLen    = 160
	forgerMaxShortFieldLen         = 128

	forgerSandboxLabelValueName      = "model-deployment-forger"
	forgerSandboxLabelValueComponent = "forge-sandbox"
)

var (
	defaultForgerPoller atomic.Pointer[ModelDeploymentForgerPoller]
	ansiEscapePattern   = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]`)

	canonicalOpFamilySet = map[string]struct{}{
		modelkernelkey.OpFamilyRMSNorm:                  {},
		modelkernelkey.OpFamilyFusedAddRMSNorm:          {},
		modelkernelkey.OpFamilyLayerNorm:                {},
		modelkernelkey.OpFamilyRopeKVAppend:             {},
		modelkernelkey.OpFamilyActivationQuant:          {},
		modelkernelkey.OpFamilyMoERouterTopK:            {},
		modelkernelkey.OpFamilyMoEPermuteUnpermute:      {},
		modelkernelkey.OpFamilyPagedAttention:           {},
		modelkernelkey.OpFamilyRaggedPrefillAttention:   {},
		modelkernelkey.OpFamilyMLALocal:                 {},
		modelkernelkey.OpFamilyLinearAttentionRecurrent: {},
		modelkernelkey.OpFamilySpeculativeVerify:        {},
		modelkernelkey.OpFamilySamplingLogits:           {},
		modelkernelkey.OpFamilyCustomElementwiseFusion:  {},
		modelkernelkey.OpFamilyMoEGroupedGEMM:           {},
		modelkernelkey.OpFamilyMoEFusedBlock:            {},
		modelkernelkey.OpFamilyFP8BlockScaledGEMM:       {},
		modelkernelkey.OpFamilyDenseGEMV:                {},
		modelkernelkey.OpFamilyCustomOp:                 {},
		modelkernelkey.OpFamilyFXSubgraph:               {},
	}

	canonicalDSLTierSet = map[string]struct{}{
		"triton_aot":   {},
		"tilelang":     {},
		"cuda_cpp_ptx": {},
		"hip_cpp":      {},
		"tvm_aot":      {},
		"cute_dsl":     {},
	}

	canonicalKernelStatusSet = map[string]struct{}{
		"queued":    {},
		"forging":   {},
		"passed":    {},
		"saturated": {},
		"failed":    {},
	}

	canonicalLiveEventSet = map[string]struct{}{
		"start":          {},
		"role":           {},
		"eval":           {},
		"decision":       {},
		"dsl_escalation": {},
		"saturated":      {},
		"warning":        {},
		"done":           {},
		"error":          {},
	}

	canonicalKBOriginSet = map[string]struct{}{
		"builtin":  {},
		"external": {},
		"overlay":  {},
	}

	canonicalRunnerPhaseSet = map[string]struct{}{
		"startup":       {},
		"architect":     {},
		"diagnostician": {},
		"implementer":   {},
		"eval":          {},
		"decision":      {},
		"publish":       {},
		"completed":     {},
		"synthesizing":  {},
		"verifying":     {},
		"probing":       {},
	}
)

// ForgerHistoryKey identifies one ModelDeploymentForger role inside the poller snapshot.
type ForgerHistoryKey struct {
	Namespace string
	Forger    string
	Role      string
}

// ForgerRoleTargetMeta carries stable engine and architecture metadata resolved for a role.
type ForgerRoleTargetMeta struct {
	ModelName string
	Engine    string
	Arch      string
}

// ForgerLiveSandboxEntry pairs one scraped live sandbox payload with the exact PodUID scraped.
type ForgerLiveSandboxEntry struct {
	PodUID      string
	Generation  int64
	CollectedAt time.Time
	Metrics     *worker.ModelDeploymentForgerLiveSandboxMetrics
}

// ForgerLiveSLOObservation caches a recent live serving Goodput observation read from
// the target role's sentinel /gpustack/v1/goodput_window endpoint while forging is active.
type ForgerLiveSLOObservation struct {
	ObservedAt                       time.Time
	GoodputRequestsPerSecond         float64
	GoodputGenerationTokensPerSecond float64
	TTFTMilliseconds                 float64
	ITLMilliseconds                  float64
	ErrorRate                        float64
	SampleCount                      int64
	LatencyQuantile                  string
	HasTarget                        bool
	ServingSLOMet                    bool
}

// ForgerUnbilledGenUsage carries unbilled usage for an active generation that has exited Forging
// (Verifying, Publishing, or Promoting) before commitGenerationOutcome persists it to status.usage.
type ForgerUnbilledGenUsage struct {
	Generation int64
	Usage      *workercore.ModelDeploymentForgerGenerationUsage
}

type forgerGenKey struct {
	Namespace  string
	Forger     string
	Role       string
	Generation int64
}

// ForgerLiveRound is an immutable polling round published atomically through datax.Snapshot.
// Callers reading from Snapshot.Load() must treat every map and slice in this struct as read-only.
type ForgerLiveRound struct {
	CollectedAt   time.Time
	Sandboxes     map[ForgerHistoryKey]*ForgerLiveSandboxEntry
	UnbilledUsage map[ForgerHistoryKey]ForgerUnbilledGenUsage
	LiveSLO       map[ForgerHistoryKey]*ForgerLiveSLOObservation
	Histories     map[ForgerHistoryKey][]worker.ModelDeploymentForgerHistorySample
	RoleMeta      map[ForgerHistoryKey]ForgerRoleTargetMeta
}

// DeploymentCumulativeTokens holds deployment-wide restart-safe cumulative token totals across
// persisted status.usage and unbilled active sandbox live deltas.
type DeploymentCumulativeTokens struct {
	Input        int64
	Output       int64
	Reasoning    int64
	Cached       *int64
	Total        int64
	CostMicrousd int64
}

// ModelDeploymentForgerPoller runs on every worker replica (NeedLeaderElection == false), scraping
// active Phase == Forging ForgeSandbox Pods from informer caches with bounded concurrency and
// publishing immutable live snapshots and per-role rolling history via datax.Snapshot.
type ModelDeploymentForgerPoller struct {
	client                ctrlcli.Reader
	httpClient            *http.Client
	goodputClient         ModelDeploymentForgerGoodputClient
	resolveSentinelTarget func(
		ctx context.Context,
		md *workercore.ModelDeployment,
		role *workercore.ModelDeploymentRole,
		pod *core.Pod,
	) (runtimecontrol.Target, error)
	period          time.Duration
	sloPollInterval time.Duration
	now             func() time.Time
	metricsPort     int

	round datax.Snapshot[ForgerLiveRound]

	// rings, ringUIDs, lastLiveSLO, and lastSLOPolledAt are owned exclusively by the single poller loop goroutine.
	rings         map[ForgerHistoryKey]*datax.RingBuffer[worker.ModelDeploymentForgerHistorySample]
	ringUIDs      map[ForgerHistoryKey]types.UID
	lastLiveSLO   map[ForgerHistoryKey]*ForgerLiveSLOObservation
	lastSLOPolled map[ForgerHistoryKey]time.Time

	liveUsageMu   sync.RWMutex
	lastLiveUsage map[forgerGenKey]*workercore.ModelDeploymentForgerGenerationUsage
}

var (
	_ ctrlmanager.Runnable               = (*ModelDeploymentForgerPoller)(nil)
	_ ctrlmanager.LeaderElectionRunnable = (*ModelDeploymentForgerPoller)(nil)
)

// DefaultModelDeploymentForgerPoller returns the process-wide poller registered during worker
// controller setup, or nil before setup has run.
func DefaultModelDeploymentForgerPoller() *ModelDeploymentForgerPoller {
	return defaultForgerPoller.Load()
}

func setDefaultModelDeploymentForgerPoller(p *ModelDeploymentForgerPoller) {
	defaultForgerPoller.Store(p)
}

// ForgerPollerOption configures a ModelDeploymentForgerPoller.
type ForgerPollerOption func(*ModelDeploymentForgerPoller)

// WithForgerPollerPeriod sets the polling interval, clamped to at least 5 seconds.
func WithForgerPollerPeriod(d time.Duration) ForgerPollerOption {
	return func(p *ModelDeploymentForgerPoller) {
		if d > 0 {
			p.period = max(d, forgerPollerMinPeriod)
		}
	}
}

// WithForgerPollerHTTPClient overrides the HTTP client used to scrape sandbox Pods.
func WithForgerPollerHTTPClient(c *http.Client) ForgerPollerOption {
	return func(p *ModelDeploymentForgerPoller) {
		if c != nil {
			p.httpClient = c
		}
	}
}

// WithForgerPollerClock overrides the wall clock used to stamp rounds and history samples.
func WithForgerPollerClock(now func() time.Time) ForgerPollerOption {
	return func(p *ModelDeploymentForgerPoller) {
		if now != nil {
			p.now = now
		}
	}
}

// WithForgerPollerMetricsPort overrides the sandbox metrics port (used in tests).
func WithForgerPollerMetricsPort(port int) ForgerPollerOption {
	return func(p *ModelDeploymentForgerPoller) {
		if port > 0 {
			p.metricsPort = port
		}
	}
}

// WithForgerPollerGoodputClient overrides the sentinel client used to poll /gpustack/v1/goodput_window.
func WithForgerPollerGoodputClient(c ModelDeploymentForgerGoodputClient) ForgerPollerOption {
	return func(p *ModelDeploymentForgerPoller) {
		if c != nil {
			p.goodputClient = c
		}
	}
}

// WithForgerPollerSentinelTargetResolver overrides sentinel target resolution for live SLO polling.
func WithForgerPollerSentinelTargetResolver(
	fn func(
		ctx context.Context,
		md *workercore.ModelDeployment,
		role *workercore.ModelDeploymentRole,
		pod *core.Pod,
	) (runtimecontrol.Target, error),
) ForgerPollerOption {
	return func(p *ModelDeploymentForgerPoller) {
		if fn != nil {
			p.resolveSentinelTarget = fn
		}
	}
}

// WithForgerPollerSLOInterval sets the minimum interval between live /gpustack/v1/goodput_window polls per role.
func WithForgerPollerSLOInterval(d time.Duration) ForgerPollerOption {
	return func(p *ModelDeploymentForgerPoller) {
		if d > 0 {
			p.sloPollInterval = d
		}
	}
}

// NewModelDeploymentForgerPoller creates an all-replica bounded poller backed by informer caches.
func NewModelDeploymentForgerPoller(
	client ctrlcli.Reader,
	opts ...ForgerPollerOption,
) *ModelDeploymentForgerPoller {
	p := &ModelDeploymentForgerPoller{
		client: client,
		httpClient: &http.Client{
			Transport: httpx.Transport(httpx.TransportOptions().WithoutProxy()),
			Timeout:   forgerPollerScrapeTimeout,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		goodputClient:   defaultForgerProbeClient,
		period:          forgerPollerDefaultPeriod,
		sloPollInterval: forgerPollerDefaultSLOInterval,
		now:             time.Now,
		rings:           make(map[ForgerHistoryKey]*datax.RingBuffer[worker.ModelDeploymentForgerHistorySample]),
		ringUIDs:        make(map[ForgerHistoryKey]types.UID),
		lastLiveSLO:     make(map[ForgerHistoryKey]*ForgerLiveSLOObservation),
		lastSLOPolled:   make(map[ForgerHistoryKey]time.Time),
		lastLiveUsage:   make(map[forgerGenKey]*workercore.ModelDeploymentForgerGenerationUsage),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(p)
		}
	}
	return p
}

// NeedLeaderElection returns false so every worker replica maintains warm live snapshots and
// rolling ring-buffer history for aggregated /metrics subresource requests.
func (p *ModelDeploymentForgerPoller) NeedLeaderElection() bool {
	return false
}

// Period returns the configured polling period.
func (p *ModelDeploymentForgerPoller) Period() time.Duration {
	if p == nil || p.period <= 0 {
		return forgerPollerDefaultPeriod
	}
	return p.period
}

// Snapshot returns the latest atomically published immutable polling round, or nil before the
// first round completes.
func (p *ModelDeploymentForgerPoller) Snapshot() *ForgerLiveRound {
	if p == nil {
		return nil
	}
	return p.round.Load()
}

// LastLiveUsage returns a deep copy of the latest scraped live usage for (namespace, forger,
// role, generation), or nil when none is cached.
func (p *ModelDeploymentForgerPoller) LastLiveUsage(
	namespace, forger, role string,
	generation int64,
) *workercore.ModelDeploymentForgerGenerationUsage {
	if p == nil || generation <= 0 {
		return nil
	}
	genKey := forgerGenKey{
		Namespace:  namespace,
		Forger:     forger,
		Role:       role,
		Generation: generation,
	}
	p.liveUsageMu.RLock()
	cached := p.lastLiveUsage[genKey]
	var out *workercore.ModelDeploymentForgerGenerationUsage
	if cached != nil {
		out = cached.DeepCopy()
	}
	p.liveUsageMu.RUnlock()
	if out != nil {
		return out
	}
	round := p.Snapshot()
	if round == nil {
		return nil
	}
	histKey := ForgerHistoryKey{Namespace: namespace, Forger: forger, Role: role}
	if ub, ok := round.UnbilledUsage[histKey]; ok && ub.Generation == generation && ub.Usage != nil {
		return ub.Usage.DeepCopy()
	}
	if entry := round.Sandboxes[histKey]; entry != nil && entry.Generation == generation &&
		entry.Metrics != nil && entry.Metrics.Usage != nil {
		return entry.Metrics.Usage.DeepCopy()
	}
	return nil
}

// Start runs the bounded polling loop until ctx is canceled.
func (p *ModelDeploymentForgerPoller) Start(ctx context.Context) error {
	return waitx.RepeatUntilContextCancel(ctx, p.period, true, func(ctx context.Context) error {
		p.PollOnce(ctx)
		return nil
	})
}

type forgerScrapeTarget struct {
	key        ForgerHistoryKey
	mdf        *workercore.ModelDeploymentForger
	sb         *workercore.ModelDeploymentForgerSandboxStatus
	pod        *core.Pod
	role       string
	generation int64
}

type forgerSLOPollTarget struct {
	key    ForgerHistoryKey
	mdf    *workercore.ModelDeploymentForger
	md     *workercore.ModelDeployment
	mdRole *workercore.ModelDeploymentRole
	rs     *workercore.ModelDeploymentForgerRoleStatus
	pod    *core.Pod
	role   string
}

func isForgerRoleActiveForLiveSLO(phase workercore.ModelDeploymentForgerRolePhase) bool {
	switch phase {
	case workercore.ModelDeploymentForgerRolePhaseProbing,
		workercore.ModelDeploymentForgerRolePhaseForging,
		workercore.ModelDeploymentForgerRolePhaseVerifying,
		workercore.ModelDeploymentForgerRolePhasePublishing,
		workercore.ModelDeploymentForgerRolePhasePromoting:
		return true
	default:
		return false
	}
}

func shouldPollForgerRoleLiveSLO(
	mdf *workercore.ModelDeploymentForger,
	md *workercore.ModelDeployment,
	rs *workercore.ModelDeploymentForgerRoleStatus,
) bool {
	if mdf == nil || rs == nil || mdf.Spec.Suspend || !mdf.DeletionTimestamp.IsZero() {
		return false
	}
	// A TOKENIZE ROLE IS NEVER POLLED, whatever phase its status carries: the role exposes
	// no goodput window and no phase it was left in turns a CPU preprocessing Pod into a
	// serving endpoint worth reading.
	if md != nil {
		if mdRole := findModelDeploymentSpecRole(md, rs.Name); mdRole != nil && modelDeploymentRoleIsTokenize(mdRole) {
			return false
		}
	}
	if isForgerRoleActiveForLiveSLO(rs.Phase) {
		return true
	}
	if rs.Phase == workercore.ModelDeploymentForgerRolePhaseIdle || rs.Phase == "" {
		if roleSpec := findForgerSpecRole(mdf, rs.Name); roleSpec != nil && roleSpec.SLO != nil {
			return true
		}
		if strings.TrimSpace(rs.ActiveKernelArtifact) != "" {
			return true
		}
		if md != nil {
			if mdRole := findModelDeploymentSpecRole(md, rs.Name); mdRole != nil &&
				mdRole.KernelArtifactRef != nil && strings.TrimSpace(mdRole.KernelArtifactRef.Name) != "" {
				return true
			}
		}
		if rs.SLOState != nil && (rs.SLOState.SLOFingerprint != "" ||
			rs.SLOState.PromotedGoodputBaseline != nil ||
			rs.SLOState.LiveGoodput != nil ||
			rs.SLOState.CalibratedTarget != nil) {
			return true
		}
	}
	return false
}

// PollOnce executes one bounded polling round, updating poller-owned RingBuffer queues and
// atomically publishing an immutable ForgerLiveRound via datax.Snapshot.
func (p *ModelDeploymentForgerPoller) PollOnce(ctx context.Context) {
	if p == nil || p.client == nil {
		return
	}
	now := p.now().UTC()

	forgerList := &workercore.ModelDeploymentForgerList{}
	if err := p.client.List(ctx, forgerList); err != nil {
		ctrl.Log.WithName("forger-poller").V(2).Error(err, "list ModelDeploymentForgers")
		return
	}

	mdList := &workercore.ModelDeploymentList{}
	mdByKey := make(map[types.NamespacedName]*workercore.ModelDeployment)
	if err := p.client.List(ctx, mdList); err == nil {
		for i := range mdList.Items {
			md := &mdList.Items[i]
			mdByKey[types.NamespacedName{Namespace: md.Namespace, Name: md.Name}] = md
		}
	}

	// List only ForgeSandbox Pods from the informer cache using component labels.
	podList := &core.PodList{}
	podByKey := make(map[types.NamespacedName]*core.Pod)
	if err := p.client.List(ctx, podList, ctrlcli.MatchingLabels{
		modelforger.SandboxLabelName:      forgerSandboxLabelValueName,
		modelforger.SandboxLabelComponent: forgerSandboxLabelValueComponent,
	}); err == nil {
		for i := range podList.Items {
			pod := &podList.Items[i]
			podByKey[types.NamespacedName{Namespace: pod.Namespace, Name: pod.Name}] = pod
		}
	}

	var scrapeTargets []forgerScrapeTarget
	for i := range forgerList.Items {
		mdf := &forgerList.Items[i]
		for j := range mdf.Status.Roles {
			rs := &mdf.Status.Roles[j]
			if rs.Phase != workercore.ModelDeploymentForgerRolePhaseForging {
				continue
			}
			if rs.ActiveSandbox == nil || strings.TrimSpace(rs.ActiveSandbox.PodName) == "" {
				continue
			}
			pod := podByKey[types.NamespacedName{Namespace: mdf.Namespace, Name: rs.ActiveSandbox.PodName}]
			scrapeTargets = append(scrapeTargets, forgerScrapeTarget{
				key:        ForgerHistoryKey{Namespace: mdf.Namespace, Forger: mdf.Name, Role: rs.Name},
				mdf:        mdf,
				sb:         rs.ActiveSandbox,
				pod:        pod,
				role:       rs.Name,
				generation: rs.ActiveGeneration,
			})
		}
	}

	// Scrape active sandboxes concurrently with a strict concurrency cap of 8.
	scraped := make([]*ForgerLiveSandboxEntry, len(scrapeTargets))
	if len(scrapeTargets) > 0 {
		sem := make(chan struct{}, forgerPollerMaxConcurrency)
		var wg sync.WaitGroup
		for idx := range scrapeTargets {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-ctx.Done():
					return
				}
				target := scrapeTargets[i]
				metrics := ScrapeSandboxPodMetrics(
					ctx,
					p.httpClient,
					target.sb,
					target.pod,
					p.metricsPort,
				)
				scraped[i] = &ForgerLiveSandboxEntry{
					PodUID:      target.sb.PodUID,
					Generation:  target.generation,
					CollectedAt: now,
					Metrics:     metrics,
				}
			}(idx)
		}
		wg.Wait()
	}

	sandboxes := make(map[ForgerHistoryKey]*ForgerLiveSandboxEntry, len(scrapeTargets))
	for i, target := range scrapeTargets {
		if scraped[i] != nil {
			sandboxes[target.key] = scraped[i]
		}
	}

	// Lazily load Nodes, ModelKernelArtifacts, and ModelDeploymentForgerStateArtifacts from local
	// informer caches when needed for stable hardware arch or unbilled generation usage lookup.
	var cachedNodes []core.Node
	nodesLoaded := false
	loadNodes := func() []core.Node {
		if !nodesLoaded {
			nodesLoaded = true
			nl := &core.NodeList{}
			if err := p.client.List(ctx, nl); err == nil {
				cachedNodes = nl.Items
				slices.SortFunc(cachedNodes, func(a, b core.Node) int {
					return strings.Compare(a.Name, b.Name)
				})
			}
		}
		return cachedNodes
	}

	var mkaByKey map[types.NamespacedName]*workercore.ModelKernelArtifact
	loadMKA := func(ns, name string) *workercore.ModelKernelArtifact {
		if strings.TrimSpace(name) == "" {
			return nil
		}
		if mkaByKey == nil {
			mkaByKey = make(map[types.NamespacedName]*workercore.ModelKernelArtifact)
			list := &workercore.ModelKernelArtifactList{}
			if err := p.client.List(ctx, list); err == nil {
				for i := range list.Items {
					a := &list.Items[i]
					mkaByKey[types.NamespacedName{Namespace: a.Namespace, Name: a.Name}] = a
				}
			}
		}
		return mkaByKey[types.NamespacedName{Namespace: ns, Name: name}]
	}

	var saByKey map[types.NamespacedName]*workercore.ModelDeploymentForgerStateArtifact
	loadStateArtifact := func(ns, name string) *workercore.ModelDeploymentForgerStateArtifact {
		if strings.TrimSpace(name) == "" {
			return nil
		}
		if saByKey == nil {
			saByKey = make(map[types.NamespacedName]*workercore.ModelDeploymentForgerStateArtifact)
			list := &workercore.ModelDeploymentForgerStateArtifactList{}
			if err := p.client.List(ctx, list); err == nil {
				for i := range list.Items {
					a := &list.Items[i]
					saByKey[types.NamespacedName{Namespace: a.Namespace, Name: a.Name}] = a
				}
			}
		}
		return saByKey[types.NamespacedName{Namespace: ns, Name: name}]
	}

	activeKeys := make(map[ForgerHistoryKey]struct{})
	activeGenKeys := make(map[forgerGenKey]struct{})
	unbilledUsage := make(map[ForgerHistoryKey]ForgerUnbilledGenUsage)
	roleMeta := make(map[ForgerHistoryKey]ForgerRoleTargetMeta)
	histories := make(map[ForgerHistoryKey][]worker.ModelDeploymentForgerHistorySample)

	// Poll live /gpustack/v1/goodput_window on a bounded cadence for active roles so
	// gpustack_forger_slo_observed tracks live serving throughput and latency during Forging
	// without mutating sloState.promotedGoodputBaseline.
	liveSLO := p.pollLiveSLOs(ctx, forgerList.Items, mdByKey, now)

	// First pass: capture latest live usage for Forging roles and resolve unbilled usage across
	// Verifying, Publishing, and Promoting so deployment-wide cumulative tokens never drop backwards.
	p.liveUsageMu.Lock()
	for i := range forgerList.Items {
		mdf := &forgerList.Items[i]
		roles := EffectiveForgerRoleStatuses(mdf)
		for j := range roles {
			rs := &roles[j]
			key := ForgerHistoryKey{Namespace: mdf.Namespace, Forger: mdf.Name, Role: rs.Name}
			if rs.ActiveGeneration <= 0 || isForgerGenerationAlreadyBilled(rs) {
				continue
			}
			genKey := forgerGenKey{Namespace: mdf.Namespace, Forger: mdf.Name, Role: rs.Name, Generation: rs.ActiveGeneration}
			if rs.Phase == workercore.ModelDeploymentForgerRolePhaseForging {
				activeGenKeys[genKey] = struct{}{}
				if entry := sandboxes[key]; entry != nil && entry.Metrics != nil && entry.Metrics.Usage != nil {
					p.lastLiveUsage[genKey] = entry.Metrics.Usage.DeepCopy()
				} else if cached := p.lastLiveUsage[genKey]; cached != nil {
					unbilledUsage[key] = ForgerUnbilledGenUsage{
						Generation: rs.ActiveGeneration,
						Usage:      cached.DeepCopy(),
					}
				}
				continue
			}
			if rs.Phase == workercore.ModelDeploymentForgerRolePhaseVerifying ||
				rs.Phase == workercore.ModelDeploymentForgerRolePhasePublishing ||
				rs.Phase == workercore.ModelDeploymentForgerRolePhasePromoting {
				activeGenKeys[genKey] = struct{}{}
				var u *workercore.ModelDeploymentForgerGenerationUsage
				if mka := loadMKA(mdf.Namespace, forgerArtifactName(mdf.Name, rs.Name, rs.ActiveGeneration)); mka != nil {
					u = decodeGenerationUsageAnnotation(mka.Annotations)
				}
				if u == nil && rs.ForgeStateRef != nil && rs.ForgeStateRef.Generation == rs.ActiveGeneration {
					if sa := loadStateArtifact(mdf.Namespace, rs.ForgeStateRef.Name); sa != nil {
						u = decodeGenerationUsageAnnotation(sa.Annotations)
					}
				}
				if u == nil {
					if cached := p.lastLiveUsage[genKey]; cached != nil {
						u = cached.DeepCopy()
					}
				}
				if u != nil {
					unbilledUsage[key] = ForgerUnbilledGenUsage{
						Generation: rs.ActiveGeneration,
						Usage:      u,
					}
				}
			}
		}
	}

	// Prune stale cached live usages for deleted, billed, or superseded generations.
	for gk := range p.lastLiveUsage {
		if _, alive := activeGenKeys[gk]; !alive {
			delete(p.lastLiveUsage, gk)
		}
	}
	p.liveUsageMu.Unlock()

	for i := range forgerList.Items {
		mdf := &forgerList.Items[i]
		md := mdByKey[types.NamespacedName{Namespace: mdf.Namespace, Name: mdf.Spec.TargetRef.Name}]
		cumTokens := ComputeDeploymentCumulativeTokensForRound(mdf, sandboxes, unbilledUsage)

		roles := EffectiveForgerRoleStatuses(mdf)
		for j := range roles {
			rs := &roles[j]
			key := ForgerHistoryKey{Namespace: mdf.Namespace, Forger: mdf.Name, Role: rs.Name}
			activeKeys[key] = struct{}{}

			var live *worker.ModelDeploymentForgerLiveSandboxMetrics
			if entry := sandboxes[key]; entry != nil {
				live = entry.Metrics
			}

			metaInfo := ResolveForgerRoleTargetMetaWithArtifacts(md, rs, live, loadNodes, func(name string) *workercore.ModelKernelArtifact {
				return loadMKA(mdf.Namespace, name)
			})
			roleMeta[key] = metaInfo

			roleSpec := FindForgerRoleSpec(mdf, rs.Name)
			attention := EvaluateForgerRoleAttention(mdf, roleSpec, rs, live, now)

			sample := worker.ModelDeploymentForgerHistorySample{
				Timestamp:        meta.NewTime(now),
				Phase:            string(rs.Phase),
				OuterGeneration:  rs.ActiveGeneration,
				CumulativeTokens: cumTokens.Total,
				AttentionCount:   int32(len(attention)),
			}
			if live != nil {
				sample.RunnerPhase = live.RunnerPhase
				sample.InnerGeneration = live.Generation
				if live.Usage != nil {
					sample.TotalTokens = live.Usage.TotalTokens
				}
				sample.BestSpeedup = maxLiveBestSpeedup(live)
			}
			if obs := liveSLO[key]; obs != nil && obs.SampleCount > 0 && obs.HasTarget {
				sample.SLOMet = ptr.To(obs.ServingSLOMet)
			} else if rs.SLOState != nil && rs.SLOState.LiveGoodput != nil && rs.SLOState.LiveGoodput.SampleCount > 0 {
				sample.SLOMet = ptr.To(rs.SLOState.LiveGoodput.ServingSLOMet)
			} else if rs.SLOState != nil && rs.SLOState.PromotedGoodputBaseline != nil {
				sample.SLOMet = ptr.To(rs.SLOState.PromotedGoodputBaseline.ServingSLOMet)
			}

			ring, ok := p.rings[key]
			if !ok || (mdf.UID != "" && p.ringUIDs[key] != "" && p.ringUIDs[key] != mdf.UID) {
				ring = datax.NewRingBuffer[worker.ModelDeploymentForgerHistorySample](forgerHistoryRingCapacity)
				p.rings[key] = ring
			}
			if mdf.UID != "" {
				p.ringUIDs[key] = mdf.UID
			}
			ring.Push(sample)
			histories[key] = cloneHistorySamples(ring.Data())
		}
	}

	// Prune deleted forgers/roles from the poller-owned ring map.
	for key := range p.rings {
		if _, alive := activeKeys[key]; !alive {
			delete(p.rings, key)
			delete(p.ringUIDs, key)
		}
	}

	p.round.Store(&ForgerLiveRound{
		CollectedAt:   now,
		Sandboxes:     sandboxes,
		UnbilledUsage: unbilledUsage,
		LiveSLO:       liveSLO,
		Histories:     histories,
		RoleMeta:      roleMeta,
	})
}

func (p *ModelDeploymentForgerPoller) pollLiveSLOs(
	ctx context.Context,
	forgers []workercore.ModelDeploymentForger,
	mdByKey map[types.NamespacedName]*workercore.ModelDeployment,
	now time.Time,
) map[ForgerHistoryKey]*ForgerLiveSLOObservation {
	sloInterval := p.sloPollInterval
	if sloInterval <= 0 {
		sloInterval = forgerPollerDefaultSLOInterval
	}

	activeSLOKeys := make(map[ForgerHistoryKey]struct{})
	mdPodsCache := make(map[types.NamespacedName][]core.Pod)
	loadMDPods := func(md *workercore.ModelDeployment) []core.Pod {
		mdKey := types.NamespacedName{Namespace: md.Namespace, Name: md.Name}
		if pods, ok := mdPodsCache[mdKey]; ok {
			return pods
		}
		list := &core.PodList{}
		if err := p.client.List(
			ctx,
			list,
			ctrlcli.InNamespace(md.Namespace),
			ctrlcli.MatchingLabels{
				modelDeploymentLabelKeyName:     modelDeploymentLabelValueName,
				modelDeploymentLabelKeyInstance: md.Name,
			},
		); err == nil {
			mdPodsCache[mdKey] = list.Items
			return list.Items
		}
		mdPodsCache[mdKey] = nil
		return nil
	}

	var pollTargets []forgerSLOPollTarget
	if p.goodputClient != nil {
		for i := range forgers {
			mdf := &forgers[i]
			md := mdByKey[types.NamespacedName{Namespace: mdf.Namespace, Name: mdf.Spec.TargetRef.Name}]
			roles := EffectiveForgerRoleStatuses(mdf)
			for j := range roles {
				rs := &roles[j]
				if !shouldPollForgerRoleLiveSLO(mdf, md, rs) {
					continue
				}
				mdRole := findModelDeploymentSpecRole(md, rs.Name)
				roleSpec := findForgerSpecRole(mdf, rs.Name)
				warmupWinSec := effectiveRoleActiveWarmupWindowSeconds(ctx, p.client, mdf, md, roleSpec, mdRole)
				if activeModeWarmupRemaining(mdf, warmupWinSec, now) > 0 {
					continue
				}
				key := ForgerHistoryKey{Namespace: mdf.Namespace, Forger: mdf.Name, Role: rs.Name}
				activeSLOKeys[key] = struct{}{}
				if md == nil {
					continue
				}
				if lastAt, polled := p.lastSLOPolled[key]; polled && now.Sub(lastAt) < sloInterval {
					continue
				}
				if mdRole == nil {
					continue
				}
				leaderPod := selectHealthyLeaderPodFromList(loadMDPods(md), rs.Name)
				if leaderPod == nil {
					continue
				}
				pollTargets = append(pollTargets, forgerSLOPollTarget{
					key:    key,
					mdf:    mdf,
					md:     md,
					mdRole: mdRole,
					rs:     rs,
					pod:    leaderPod,
					role:   rs.Name,
				})
			}
		}
	}

	polledObs := make([]*ForgerLiveSLOObservation, len(pollTargets))
	if len(pollTargets) > 0 {
		sem := make(chan struct{}, forgerPollerMaxConcurrency)
		var wg sync.WaitGroup
		for idx := range pollTargets {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-ctx.Done():
					return
				}
				t := pollTargets[i]
				var target runtimecontrol.Target
				if p.resolveSentinelTarget != nil {
					resolved, err := p.resolveSentinelTarget(ctx, t.md, t.mdRole, t.pod)
					if err != nil {
						return
					}
					target = resolved
				} else {
					target = defaultResolveSentinelTarget(t.md, t.mdRole, t.pod)
					if strings.TrimSpace(target.Host) == "" {
						return
					}
				}
				roleSpec := findForgerSpecRole(t.mdf, t.role)
				sloCtx := resolveForgeSLOContextForRole(
					ctx, p.client, t.mdf, t.md, roleSpec, t.mdRole, t.rs, nil, nil,
				)
				q := goodputWindowQueryFromSLO(sloCtx, 0, nil, nil)
				winSec := q.WindowSeconds
				if winSec <= 0 {
					winSec = effectiveRoleSLOWindowSeconds(ctx, p.client, t.mdf, t.md, roleSpec, t.mdRole)
				}
				if podGoodputWindowWarmupRemaining(t.pod, winSec, now) > 0 {
					return
				}
				scrapeCtx, cancel := context.WithTimeout(ctx, forgerPollerScrapeTimeout)
				defer cancel()
				gw, err := p.goodputClient.GetGoodputWindow(scrapeCtx, target, q)
				if err != nil || gw == nil {
					return
				}
				if steady, _ := goodputWindowSteadyWarmupRemaining(
					t.pod, gw, effectiveRoleSLOMetric(roleSpec), int32(math.Round(winSec)), now,
				); !steady {
					return
				}
				useCalibratedPoint := sloContextUsesCalibratedThroughputTarget(t.mdf, roleSpec, t.rs, sloCtx)
				hasTarget, met, _ := goodputWindowMeetsRoleSLO(sloCtx, gw, useCalibratedPoint)
				obsQuantile := defaultForgerSLOLatencyQuantile
				if gw.LatencyQuantile > 0 && gw.LatencyQuantile <= 1 {
					obsQuantile = gw.LatencyQuantile
				} else if sloCtx != nil && sloCtx.LatencyQuantile != nil && *sloCtx.LatencyQuantile > 0 && *sloCtx.LatencyQuantile <= 1 {
					obsQuantile = *sloCtx.LatencyQuantile
				}
				polledObs[i] = &ForgerLiveSLOObservation{
					ObservedAt:                       now,
					GoodputRequestsPerSecond:         sanitizeNonNegFloat64(gw.GoodputRequestsPerSecond),
					GoodputGenerationTokensPerSecond: sanitizeNonNegFloat64(gw.GoodputGenerationTokensPerSecond),
					TTFTMilliseconds:                 sanitizeNonNegFloat64(gw.TTFTMilliseconds),
					ITLMilliseconds:                  sanitizeNonNegFloat64(gw.ITLMilliseconds),
					ErrorRate:                        clampNonNegFloat64(gw.ErrorRate, 1),
					SampleCount:                      gw.TotalCompleted,
					LatencyQuantile:                  priors.FormatLatencyQuantile(obsQuantile),
					HasTarget:                        hasTarget,
					ServingSLOMet:                    met,
				}
			}(idx)
		}
		wg.Wait()
	}

	for i, t := range pollTargets {
		p.lastSLOPolled[t.key] = now
		if polledObs[i] != nil {
			p.lastLiveSLO[t.key] = polledObs[i]
		}
	}

	for key := range p.lastSLOPolled {
		if _, alive := activeSLOKeys[key]; !alive {
			delete(p.lastSLOPolled, key)
		}
	}
	for key, obs := range p.lastLiveSLO {
		if _, alive := activeSLOKeys[key]; !alive || obs == nil || now.Sub(obs.ObservedAt) > forgerPollerLiveSLOMaxAge {
			delete(p.lastLiveSLO, key)
		}
	}

	if len(p.lastLiveSLO) == 0 {
		return nil
	}
	snapshot := make(map[ForgerHistoryKey]*ForgerLiveSLOObservation, len(p.lastLiveSLO))
	for key, obs := range p.lastLiveSLO {
		cp := *obs
		snapshot[key] = &cp
	}
	return snapshot
}

func cloneHistorySamples(src []worker.ModelDeploymentForgerHistorySample) []worker.ModelDeploymentForgerHistorySample {
	if len(src) == 0 {
		return nil
	}
	out := make([]worker.ModelDeploymentForgerHistorySample, len(src))
	for i := range src {
		src[i].DeepCopyInto(&out[i])
	}
	return out
}

func maxLiveBestSpeedup(live *worker.ModelDeploymentForgerLiveSandboxMetrics) float64 {
	if live == nil {
		return 0
	}
	best := 0.0
	for i := range live.TargetKernels {
		if live.TargetKernels[i].BestSpeedup > best {
			best = live.TargetKernels[i].BestSpeedup
		}
	}
	for _, raw := range live.BestSpeedupByKey {
		if v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64); err == nil && !math.IsNaN(v) && !math.IsInf(v, 0) && v > best {
			best = v
		}
	}
	return best
}

// EffectiveForgerRoleStatuses returns mdf.Status.Roles or synthesizes Idle role entries from
// mdf.Spec.Roles when status has not been populated yet.
func EffectiveForgerRoleStatuses(mdf *workercore.ModelDeploymentForger) []workercore.ModelDeploymentForgerRoleStatus {
	if mdf == nil {
		return nil
	}
	if len(mdf.Status.Roles) > 0 {
		return mdf.Status.Roles
	}
	if len(mdf.Spec.Roles) == 0 {
		return nil
	}
	roles := make([]workercore.ModelDeploymentForgerRoleStatus, len(mdf.Spec.Roles))
	for i := range mdf.Spec.Roles {
		roles[i] = workercore.ModelDeploymentForgerRoleStatus{
			Name:  mdf.Spec.Roles[i].Name,
			Phase: workercore.ModelDeploymentForgerRolePhaseIdle,
		}
	}
	return roles
}

// FindForgerRoleSpec returns the matching ModelDeploymentForgerRoleSpec for roleName, or nil.
func FindForgerRoleSpec(
	mdf *workercore.ModelDeploymentForger,
	roleName string,
) *workercore.ModelDeploymentForgerRoleSpec {
	if mdf == nil {
		return nil
	}
	for i := range mdf.Spec.Roles {
		if mdf.Spec.Roles[i].Name == roleName {
			return &mdf.Spec.Roles[i]
		}
	}
	return nil
}

// EffectiveForgerModeName returns the effective mode string (defaulting to Shadow).
func EffectiveForgerModeName(mdf *workercore.ModelDeploymentForger) string {
	if mdf == nil {
		return string(workercore.ModelDeploymentForgerModeShadow)
	}
	return string(effectiveForgerMode(mdf))
}

// ResolveForgerRoleTargetMeta derives stable modelName, engine, and arch labels for a role so
// Prometheus identity labels never churn when a role transitions between Idle and Forging and
// never accept unbounded strings from untrusted :9095 payloads.
func ResolveForgerRoleTargetMeta(
	md *workercore.ModelDeployment,
	rs *workercore.ModelDeploymentForgerRoleStatus,
	live *worker.ModelDeploymentForgerLiveSandboxMetrics,
	loadNodes func() []core.Node,
) ForgerRoleTargetMeta {
	return ResolveForgerRoleTargetMetaWithArtifacts(md, rs, live, loadNodes, nil)
}

// ResolveForgerRoleTargetMetaWithArtifacts resolves stable engine and arch metadata using bounded
// canonical allowlists and deterministic artifact/node lookups.
func ResolveForgerRoleTargetMetaWithArtifacts(
	md *workercore.ModelDeployment,
	rs *workercore.ModelDeploymentForgerRoleStatus,
	live *worker.ModelDeploymentForgerLiveSandboxMetrics,
	loadNodes func() []core.Node,
	loadMKA func(name string) *workercore.ModelKernelArtifact,
) ForgerRoleTargetMeta {
	metaInfo := ForgerRoleTargetMeta{
		Engine: "unknown",
		Arch:   "unknown",
	}
	if md != nil {
		metaInfo.ModelName = strings.TrimSpace(md.Spec.Model.Name)
		if eng, err := modelkernelkey.NormalizeEngine(md.Spec.Engine.Name); err == nil {
			metaInfo.Engine = eng
		}
	} else if live != nil && live.Target != nil {
		if eng, err := modelkernelkey.NormalizeEngine(live.Target.Engine); err == nil {
			metaInfo.Engine = eng
		}
	}

	// 1. Prefer observed bottlenecks (canonical LocalKernelKey carries stable hardware arch).
	if rs != nil {
		caps := modelkernelkey.OpCapabilities{AllowCaptureUnits: true, FP8BlockScaledGEMM: true}
		for i := range rs.ObservedBottlenecks {
			if parsed, err := modelkernelkey.ParseWithCapabilities(rs.ObservedBottlenecks[i].LocalKernelKey, caps); err == nil && parsed.Arch != "" {
				metaInfo.Arch = parsed.Arch
				return metaInfo
			}
		}
	}

	// 2. Check persisted active/previous ModelKernelArtifact compatibility metadata.
	if rs != nil && loadMKA != nil {
		for _, artName := range []string{rs.ActiveKernelArtifact, rs.PreviousKernelArtifact} {
			if mka := loadMKA(artName); mka != nil {
				if arch, err := modelkernelkey.NormalizeArch(
					mka.Spec.Compatibility.Manufacturer,
					mka.Spec.Compatibility.Architecture,
				); err == nil && arch != "" {
					metaInfo.Arch = arch
					return metaInfo
				}
			}
		}
	}

	// 3. Check exact sandbox NodeName in cluster Node metadata (never pick an arbitrary unsorted Node).
	var nodes []core.Node
	if loadNodes != nil {
		nodes = loadNodes()
	}
	if rs != nil && rs.ActiveSandbox != nil && rs.ActiveSandbox.NodeName != "" {
		for i := range nodes {
			if nodes[i].Name == rs.ActiveSandbox.NodeName {
				if hw := modelkernelkey.ExtractNodeHardwareFromNode(&nodes[i]); len(hw) > 0 && hw[0].Arch != "" {
					metaInfo.Arch = hw[0].Arch
					return metaInfo
				}
			}
		}
	}

	// 4. Accept live.Target.GPUArch ONLY when normalized and corroborated by cluster NodeHardware,
	// preventing untrusted :9095 payloads from injecting unbounded Prometheus label cardinality.
	if live != nil && live.Target != nil && len(nodes) > 0 {
		if manu, err := modelkernelkey.NormalizeManufacturer(live.Target.Manufacturer); err == nil {
			if arch, err := modelkernelkey.NormalizeArch(manu, live.Target.GPUArch); err == nil && arch != "" {
				for i := range nodes {
					if _, matched := modelkernelkey.MatchNodeLabels(manu, arch, nodes[i].Labels); matched {
						metaInfo.Arch = arch
						return metaInfo
					}
				}
			}
		}
	}

	return metaInfo
}

// ComputeDeploymentCumulativeTokens computes restart-safe deployment-wide cumulative tokens as
// persisted status.usage plus unbilled active sandbox live deltas, deduplicated by PodUID and
// guarded against double-counting at the generation billing boundary.
func ComputeDeploymentCumulativeTokens(
	mdf *workercore.ModelDeploymentForger,
	sandboxes map[ForgerHistoryKey]*ForgerLiveSandboxEntry,
) DeploymentCumulativeTokens {
	return ComputeDeploymentCumulativeTokensForRound(mdf, sandboxes, nil)
}

// ComputeDeploymentCumulativeTokensForRound computes deployment-wide cumulative tokens across
// persisted status.usage, unbilled active Forging sandboxes (deduped by PodUID), and unbilled
// post-Forging active generations (Verifying, Publishing, Promoting) before terminal billing.
func ComputeDeploymentCumulativeTokensForRound(
	mdf *workercore.ModelDeploymentForger,
	sandboxes map[ForgerHistoryKey]*ForgerLiveSandboxEntry,
	unbilled map[ForgerHistoryKey]ForgerUnbilledGenUsage,
) DeploymentCumulativeTokens {
	var totals DeploymentCumulativeTokens
	if mdf == nil {
		return totals
	}
	if mdf.Status.Usage != nil {
		totals.Input = mdf.Status.Usage.InputTokens
		totals.Output = mdf.Status.Usage.OutputTokens
		totals.Reasoning = mdf.Status.Usage.ReasoningTokens
		totals.Cached = modelstore.CloneOptionalNonNegativeInt64(mdf.Status.Usage.CachedTokens)
		totals.Total = mdf.Status.Usage.TotalTokens
		totals.CostMicrousd = mdf.Status.Usage.CostMicrousd
	}
	if len(sandboxes) == 0 && len(unbilled) == 0 {
		return totals
	}

	addUsage := func(u *workercore.ModelDeploymentForgerGenerationUsage) {
		if u == nil {
			return
		}
		totals.Input = modelstore.SaturatingAddInt64(totals.Input, u.InputTokens)
		totals.Output = modelstore.SaturatingAddInt64(totals.Output, u.OutputTokens)
		totals.Reasoning = modelstore.SaturatingAddInt64(totals.Reasoning, u.ReasoningTokens)
		totals.Cached = modelstore.SaturatingAddOptionalInt64(totals.Cached, u.CachedTokens)
		totals.Total = modelstore.SaturatingAddInt64(totals.Total, u.TotalTokens)
		totals.CostMicrousd = modelstore.SaturatingAddInt64(totals.CostMicrousd, u.CostMicrousd)
	}

	seenPodUIDs := make(map[string]struct{}, len(mdf.Status.Roles))
	seenRoleGens := make(map[forgerGenKey]struct{}, len(mdf.Status.Roles))
	for i := range mdf.Status.Roles {
		rs := &mdf.Status.Roles[i]
		if isForgerGenerationAlreadyBilled(rs) {
			continue
		}
		key := ForgerHistoryKey{Namespace: mdf.Namespace, Forger: mdf.Name, Role: rs.Name}
		roleGen := forgerGenKey{Namespace: mdf.Namespace, Forger: mdf.Name, Role: rs.Name, Generation: rs.ActiveGeneration}
		if _, dup := seenRoleGens[roleGen]; dup {
			continue
		}

		if rs.ActiveSandbox != nil && strings.TrimSpace(rs.ActiveSandbox.PodUID) != "" {
			podUID := strings.TrimSpace(rs.ActiveSandbox.PodUID)
			if _, dup := seenPodUIDs[podUID]; dup {
				continue
			}
			if entry := sandboxes[key]; entry != nil && entry.PodUID == podUID &&
				entry.Metrics != nil && entry.Metrics.Usage != nil {
				seenPodUIDs[podUID] = struct{}{}
				seenRoleGens[roleGen] = struct{}{}
				addUsage(entry.Metrics.Usage)
				continue
			}
		}

		if rs.ActiveGeneration > 0 && unbilled != nil {
			if ub, ok := unbilled[key]; ok && ub.Generation == rs.ActiveGeneration && ub.Usage != nil {
				seenRoleGens[roleGen] = struct{}{}
				addUsage(ub.Usage)
			}
		}
	}
	return totals
}

func isForgerGenerationAlreadyBilled(rs *workercore.ModelDeploymentForgerRoleStatus) bool {
	if rs == nil || len(rs.Generations) == 0 {
		return false
	}
	last := &rs.Generations[len(rs.Generations)-1]
	return last.Generation >= rs.ActiveGeneration && last.Usage != nil
}

// CanonicalOpFamily clamps raw to the closed set of 20 canonical single-GPU op families or "other".
func CanonicalOpFamily(raw string) string {
	norm := strings.ToLower(strings.TrimSpace(raw))
	if _, ok := canonicalOpFamilySet[norm]; ok {
		return norm
	}
	return "other"
}

// CanonicalDSLTier clamps raw to DSL_TIER_IDS or returns empty string when unset or unrecognized.
func CanonicalDSLTier(raw string) string {
	norm := strings.ToLower(strings.TrimSpace(raw))
	if _, ok := canonicalDSLTierSet[norm]; ok {
		return norm
	}
	return ""
}

// CanonicalRunnerPhase clamps raw to the closed set of known runner phases or "other" (empty stays empty).
func CanonicalRunnerPhase(raw string) string {
	norm := strings.ToLower(strings.TrimSpace(raw))
	if norm == "" {
		return ""
	}
	if _, ok := canonicalRunnerPhaseSet[norm]; ok {
		return norm
	}
	return "other"
}

// CanonicalArtifactFormatLabel clamps raw to "python_source", "device_aot", or "other".
func CanonicalArtifactFormatLabel(raw string) string {
	norm := canonicalArtifactFormat(raw)
	if norm == "" {
		return "other"
	}
	return norm
}

// SandboxMetricsPortOf resolves the ForgeSandbox metrics TCP port on pod, defaulting to 9095.
func SandboxMetricsPortOf(pod *core.Pod, overridePort int) int {
	if overridePort > 0 {
		return overridePort
	}
	if pod == nil {
		return int(modelforger.ForgeSandboxMetricsPort)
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

// ScrapeSandboxPodMetrics performs one bounded HTTP scrape against a resolved ForgeSandbox Pod.
func ScrapeSandboxPodMetrics(
	ctx context.Context,
	httpClient *http.Client,
	sb *workercore.ModelDeploymentForgerSandboxStatus,
	pod *core.Pod,
	overridePort int,
) *worker.ModelDeploymentForgerLiveSandboxMetrics {
	out := &worker.ModelDeploymentForgerLiveSandboxMetrics{
		PodName:   sb.PodName,
		StartedAt: sb.StartedAt.DeepCopy(),
	}

	if pod == nil {
		out.ScrapeError = "active sandbox Pod not found"
		return out
	}
	if sb.PodUID != "" && string(pod.UID) != sb.PodUID {
		out.ScrapeError = "sandbox Pod UID mismatch"
		return out
	}

	podIP := strings.TrimSpace(pod.Status.PodIP)
	out.PodIP = podIP
	if podIP == "" {
		// Pod is awaiting scheduling or Kueue admission; leave Active=false without raising a
		// false-positive ScrapeError alert.
		return out
	}
	if pod.Status.Phase == core.PodSucceeded || pod.Status.Phase == core.PodFailed {
		out.ScrapeError = fmt.Sprintf("sandbox Pod is %s", pod.Status.Phase)
		return out
	}
	// If initContainer statuses are populated and forge-runner is not yet Running (for example
	// image pull or pre-runner initContainers) or has already terminated, skip dialing :9095
	// rather than raising a false-positive ScrapeError.
	for i := range pod.Status.InitContainerStatuses {
		st := &pod.Status.InitContainerStatuses[i]
		if st.Name == modelforger.RunnerContainerName {
			if st.State.Running == nil {
				return out
			}
			break
		}
	}

	scrapeCtx, cancel := context.WithTimeout(ctx, forgerPollerScrapeTimeout)
	defer cancel()

	port := SandboxMetricsPortOf(pod, overridePort)
	endpoint := "http://" + net.JoinHostPort(podIP, strconv.Itoa(port)) + ForgerLiveMetricsPath
	req, err := http.NewRequestWithContext(scrapeCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		out.ScrapeError = fmt.Sprintf("build scrape request: %v", err)
		return out
	}
	req.Header.Set("Accept", "application/json")

	client := httpClient
	if client == nil {
		client = &http.Client{
			Timeout: forgerPollerScrapeTimeout,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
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

	body, err := io.ReadAll(io.LimitReader(resp.Body, forgerPollerMaxBodyBytes+1))
	if err != nil {
		out.ScrapeError = fmt.Sprintf("read sandbox metrics response: %v", err)
		return out
	}
	if len(body) > forgerPollerMaxBodyBytes {
		out.ScrapeError = "sandbox metrics payload exceeds size limit"
		return out
	}

	if err := DecodeLiveSandboxMetricsPayload(body, out); err != nil {
		out.ScrapeError = fmt.Sprintf("decode sandbox metrics: %v", err)
		return out
	}
	return out
}

type rawLiveSandboxDecision struct {
	Mode       string `json:"mode,omitempty"`
	Calls      int64  `json:"calls,omitempty"`
	Fallbacks  int64  `json:"fallbacks,omitempty"`
	LastAction string `json:"lastAction,omitempty"`
}

type rawLiveSandboxTarget struct {
	Engine        string `json:"engine,omitempty"`
	EngineVersion string `json:"engineVersion,omitempty"`
	Manufacturer  string `json:"manufacturer,omitempty"`
	GPUArch       string `json:"gpuArch,omitempty"`
	ModelClass    string `json:"modelClass,omitempty"`
	Role          string `json:"role,omitempty"`
}

type rawLiveSandboxKBPack struct {
	Name    string `json:"name,omitempty"`
	Version string `json:"version,omitempty"`
	Origin  string `json:"origin,omitempty"`
}

type rawLiveSandboxBudget struct {
	MaxTotalTokens       *int64 `json:"maxTotalTokens,omitempty"`
	PriorTotalTokens     int64  `json:"priorTotalTokens,omitempty"`
	RemainingTotalTokens *int64 `json:"remainingTotalTokens,omitempty"`
}

type rawLiveSandboxSLO struct {
	Metric                            string   `json:"metric,omitempty"`
	Scope                             string   `json:"scope,omitempty"`
	SLOFingerprint                    string   `json:"sloFingerprint,omitempty"`
	TargetRequestsPerSecond           *float64 `json:"targetRequestsPerSecond,omitempty"`
	TargetGenerationTokensPerSecond   *float64 `json:"targetGenerationTokensPerSecond,omitempty"`
	TargetPromptTokensPerSecond       *float64 `json:"targetPromptTokensPerSecond,omitempty"`
	TTFTTargetMilliseconds            *float64 `json:"ttftTargetMilliseconds,omitempty"`
	ITLTargetMilliseconds             *float64 `json:"itlTargetMilliseconds,omitempty"`
	LatencyQuantile                   *float64 `json:"latencyQuantile,omitempty"`
	MaxErrorRate                      *float64 `json:"maxErrorRate,omitempty"`
	ObservedRequestsPerSecond         *float64 `json:"observedRequestsPerSecond,omitempty"`
	ObservedGenerationTokensPerSecond *float64 `json:"observedGenerationTokensPerSecond,omitempty"`
	ObservedPromptTokensPerSecond     *float64 `json:"observedPromptTokensPerSecond,omitempty"`
	ObservedTTFTMilliseconds          *float64 `json:"observedTtftMilliseconds,omitempty"`
	ObservedITLMilliseconds           *float64 `json:"observedItlMilliseconds,omitempty"`
	ObservedErrorRate                 *float64 `json:"observedErrorRate,omitempty"`
	AmdahlFeasible                    *bool    `json:"amdahlFeasible,omitempty"`
	OptimizableShareRatio             *float64 `json:"optimizableShareRatio,omitempty"`
}

type rawLiveSandboxTargetKernel struct {
	LocalKernelKey      string  `json:"localKernelKey,omitempty"`
	OpFamily            string  `json:"opFamily,omitempty"`
	GPUTimeSharePercent float64 `json:"gpuTimeSharePercent,omitempty"`
	DSLTier             string  `json:"dslTier,omitempty"`
	Status              string  `json:"status,omitempty"`
	CandidatesEvaluated int64   `json:"candidatesEvaluated,omitempty"`
	CandidatesPassed    int64   `json:"candidatesPassed,omitempty"`
	BestSpeedup         float64 `json:"bestSpeedup,omitempty"`
	LastFailureReason   string  `json:"lastFailureReason,omitempty"`
}

type rawLiveSandboxEvent struct {
	TS      any      `json:"ts,omitempty"`
	Gen     *int64   `json:"gen,omitempty"`
	Key     string   `json:"key,omitempty"`
	Event   string   `json:"event,omitempty"`
	Status  string   `json:"status,omitempty"`
	Speedup *float64 `json:"speedup,omitempty"`
	Reason  string   `json:"reason,omitempty"`
}

type rawLiveSandboxMetrics struct {
	Active              *bool                        `json:"active,omitempty"`
	RunnerPhase         string                       `json:"runnerPhase,omitempty"`
	Phase               string                       `json:"phase,omitempty"`
	Generation          int64                        `json:"generation,omitempty"`
	MaxGenerations      int64                        `json:"maxGenerations,omitempty"`
	ActiveKernelKey     string                       `json:"activeKernelKey,omitempty"`
	CandidatesEvaluated int64                        `json:"candidatesEvaluated,omitempty"`
	CandidatesPassed    int64                        `json:"candidatesPassed,omitempty"`
	BestSpeedupByKey    map[string]any               `json:"bestSpeedupByKey,omitempty"`
	DecisionMode        string                       `json:"decisionMode,omitempty"`
	DecisionCalls       int64                        `json:"decisionCalls,omitempty"`
	DecisionFallbacks   int64                        `json:"decisionFallbacks,omitempty"`
	DecisionLastAction  string                       `json:"decisionLastAction,omitempty"`
	Decision            *rawLiveSandboxDecision      `json:"decision,omitempty"`
	Usage               stdjson.RawMessage           `json:"usage,omitempty"`
	StartedAt           any                          `json:"startedAt,omitempty"`
	UpdatedAt           any                          `json:"updatedAt,omitempty"`
	Target              *rawLiveSandboxTarget        `json:"target,omitempty"`
	ColdStart           *bool                        `json:"coldStart,omitempty"`
	KBPacks             []rawLiveSandboxKBPack       `json:"kbPacks,omitempty"`
	KBPacksTruncated    bool                         `json:"kbPacksTruncated,omitempty"`
	Budget              *rawLiveSandboxBudget        `json:"budget,omitempty"`
	SLO                 *rawLiveSandboxSLO           `json:"slo,omitempty"`
	TargetKernels       []rawLiveSandboxTargetKernel `json:"targetKernels,omitempty"`
	RecentEvents        []rawLiveSandboxEvent        `json:"recentEvents,omitempty"`
}

// DecodeLiveSandboxMetricsPayload decodes Contract A JSON from a ForgeSandbox :9095 endpoint
// into out, re-sanitizing untrusted strings and enforcing slice bounds and closed enums.
func DecodeLiveSandboxMetricsPayload(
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

	out.RunnerPhase = sanitizeShortString(raw.RunnerPhase, forgerMaxShortFieldLen)
	if out.RunnerPhase == "" {
		out.RunnerPhase = sanitizeShortString(raw.Phase, forgerMaxShortFieldLen)
	}
	out.Generation = max(raw.Generation, 0)
	out.MaxGenerations = max(raw.MaxGenerations, 0)
	out.ActiveKernelKey = sanitizeShortString(raw.ActiveKernelKey, 256)
	out.CandidatesEvaluated = max(raw.CandidatesEvaluated, 0)
	out.CandidatesPassed = max(raw.CandidatesPassed, 0)

	if len(raw.BestSpeedupByKey) > 0 {
		best := make(map[string]string, min(len(raw.BestSpeedupByKey), forgerMaxLiveTargetKernels))
		keys := make([]string, 0, len(raw.BestSpeedupByKey))
		for k := range raw.BestSpeedupByKey {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			if len(best) >= forgerMaxLiveTargetKernels {
				break
			}
			v := raw.BestSpeedupByKey[k]
			key := sanitizeShortString(k, 256)
			if key == "" || v == nil {
				continue
			}
			switch tv := v.(type) {
			case string:
				if trimmed := sanitizeShortString(tv, 32); trimmed != "" {
					best[key] = trimmed
				}
			case float64:
				if !math.IsNaN(tv) && !math.IsInf(tv, 0) {
					best[key] = strconv.FormatFloat(tv, 'f', -1, 64)
				}
			case int64:
				best[key] = strconv.FormatInt(tv, 10)
			default:
				if s := sanitizeShortString(fmt.Sprint(v), 32); s != "" {
					best[key] = s
				}
			}
		}
		if len(best) > 0 {
			out.BestSpeedupByKey = best
		}
	}

	out.DecisionMode = sanitizeShortString(raw.DecisionMode, forgerMaxShortFieldLen)
	out.DecisionCalls = max(raw.DecisionCalls, 0)
	out.DecisionFallbacks = max(raw.DecisionFallbacks, 0)
	out.DecisionLastAction = sanitizeShortString(raw.DecisionLastAction, forgerMaxShortFieldLen)
	if raw.Decision != nil {
		if out.DecisionMode == "" {
			out.DecisionMode = sanitizeShortString(raw.Decision.Mode, forgerMaxShortFieldLen)
		}
		if out.DecisionCalls == 0 && raw.Decision.Calls > 0 {
			out.DecisionCalls = raw.Decision.Calls
		}
		if out.DecisionFallbacks == 0 && raw.Decision.Fallbacks > 0 {
			out.DecisionFallbacks = raw.Decision.Fallbacks
		}
		if out.DecisionLastAction == "" {
			out.DecisionLastAction = sanitizeShortString(raw.Decision.LastAction, forgerMaxShortFieldLen)
		}
	}

	if len(raw.Usage) > 0 {
		if parsed, ok := modelstore.ParseIngestUsageSummary(raw.Usage); ok {
			out.Usage = generationUsageFromIngest(parsed)
		}
	}
	if ts := ParseFlexibleMetaTime(raw.StartedAt); ts != nil {
		out.StartedAt = ts
	}
	if ts := ParseFlexibleMetaTime(raw.UpdatedAt); ts != nil {
		out.UpdatedAt = ts
	}

	if raw.Target != nil {
		t := &worker.ModelDeploymentForgerLiveTarget{
			Engine:        sanitizeShortString(raw.Target.Engine, forgerMaxShortFieldLen),
			EngineVersion: sanitizeShortString(raw.Target.EngineVersion, forgerMaxShortFieldLen),
			Manufacturer:  sanitizeShortString(raw.Target.Manufacturer, forgerMaxShortFieldLen),
			GPUArch:       sanitizeShortString(raw.Target.GPUArch, forgerMaxShortFieldLen),
			ModelClass:    sanitizeShortString(raw.Target.ModelClass, forgerMaxShortFieldLen),
			Role:          sanitizeShortString(raw.Target.Role, forgerMaxShortFieldLen),
		}
		if t.Engine != "" || t.EngineVersion != "" || t.Manufacturer != "" ||
			t.GPUArch != "" || t.ModelClass != "" || t.Role != "" {
			out.Target = t
		}
	}

	if raw.ColdStart != nil {
		out.ColdStart = ptr.To(*raw.ColdStart)
	}

	out.KBPacksTruncated = raw.KBPacksTruncated
	if len(raw.KBPacks) > 0 {
		limit := len(raw.KBPacks)
		if limit > forgerMaxLiveKBPacks {
			limit = forgerMaxLiveKBPacks
			out.KBPacksTruncated = true
		}
		packs := make([]worker.ModelDeploymentForgerLiveKBPack, 0, limit)
		for i := range limit {
			p := raw.KBPacks[i]
			name := sanitizeShortString(p.Name, forgerMaxShortFieldLen)
			if name == "" {
				continue
			}
			origin := strings.ToLower(strings.TrimSpace(p.Origin))
			if _, ok := canonicalKBOriginSet[origin]; !ok {
				origin = ""
			}
			packs = append(packs, worker.ModelDeploymentForgerLiveKBPack{
				Name:    name,
				Version: sanitizeShortString(p.Version, forgerMaxShortFieldLen),
				Origin:  origin,
			})
		}
		if len(packs) > 0 {
			out.KBPacks = packs
		}
	}

	if raw.Budget != nil {
		out.Budget = &worker.ModelDeploymentForgerLiveBudget{
			MaxTotalTokens:       modelstore.CloneOptionalNonNegativeInt64(raw.Budget.MaxTotalTokens),
			PriorTotalTokens:     max(raw.Budget.PriorTotalTokens, 0),
			RemainingTotalTokens: modelstore.CloneOptionalNonNegativeInt64(raw.Budget.RemainingTotalTokens),
		}
	}

	if raw.SLO != nil {
		slo := &worker.ModelDeploymentForgerLiveSLO{
			Metric:                            sanitizeShortString(raw.SLO.Metric, forgerMaxShortFieldLen),
			Scope:                             sanitizeShortString(raw.SLO.Scope, forgerMaxShortFieldLen),
			SLOFingerprint:                    sanitizeShortString(raw.SLO.SLOFingerprint, forgerMaxShortFieldLen),
			TargetRequestsPerSecond:           sanitizeOptionalNonNegFloat64(raw.SLO.TargetRequestsPerSecond),
			TargetGenerationTokensPerSecond:   sanitizeOptionalNonNegFloat64(raw.SLO.TargetGenerationTokensPerSecond),
			TargetPromptTokensPerSecond:       sanitizeOptionalNonNegFloat64(raw.SLO.TargetPromptTokensPerSecond),
			TTFTTargetMilliseconds:            sanitizeOptionalNonNegFloat64(raw.SLO.TTFTTargetMilliseconds),
			ITLTargetMilliseconds:             sanitizeOptionalNonNegFloat64(raw.SLO.ITLTargetMilliseconds),
			LatencyQuantile:                   sanitizeOptionalUnitFloat64(raw.SLO.LatencyQuantile),
			MaxErrorRate:                      sanitizeOptionalUnitFloat64(raw.SLO.MaxErrorRate),
			ObservedRequestsPerSecond:         sanitizeOptionalNonNegFloat64(raw.SLO.ObservedRequestsPerSecond),
			ObservedGenerationTokensPerSecond: sanitizeOptionalNonNegFloat64(raw.SLO.ObservedGenerationTokensPerSecond),
			ObservedPromptTokensPerSecond:     sanitizeOptionalNonNegFloat64(raw.SLO.ObservedPromptTokensPerSecond),
			ObservedTTFTMilliseconds:          sanitizeOptionalNonNegFloat64(raw.SLO.ObservedTTFTMilliseconds),
			ObservedITLMilliseconds:           sanitizeOptionalNonNegFloat64(raw.SLO.ObservedITLMilliseconds),
			ObservedErrorRate:                 sanitizeOptionalUnitFloat64(raw.SLO.ObservedErrorRate),
			OptimizableShareRatio:             sanitizeOptionalUnitFloat64(raw.SLO.OptimizableShareRatio),
		}
		if raw.SLO.AmdahlFeasible != nil {
			slo.AmdahlFeasible = ptr.To(*raw.SLO.AmdahlFeasible)
		}
		out.SLO = slo
	}

	if len(raw.TargetKernels) > 0 {
		limit := min(len(raw.TargetKernels), forgerMaxLiveTargetKernels)
		kernels := make([]worker.ModelDeploymentForgerLiveTargetKernel, 0, limit)
		for i := range limit {
			tk := raw.TargetKernels[i]
			lkk := sanitizeShortString(tk.LocalKernelKey, 256)
			if lkk == "" {
				continue
			}
			status := strings.ToLower(strings.TrimSpace(tk.Status))
			if _, ok := canonicalKernelStatusSet[status]; !ok {
				status = ""
			}
			kernels = append(kernels, worker.ModelDeploymentForgerLiveTargetKernel{
				LocalKernelKey:      lkk,
				OpFamily:            sanitizeShortString(tk.OpFamily, forgerMaxShortFieldLen),
				GPUTimeSharePercent: clampNonNegFloat64(tk.GPUTimeSharePercent, 100),
				DSLTier:             CanonicalDSLTier(tk.DSLTier),
				Status:              status,
				CandidatesEvaluated: max(tk.CandidatesEvaluated, 0),
				CandidatesPassed:    max(tk.CandidatesPassed, 0),
				BestSpeedup:         sanitizeNonNegFloat64(tk.BestSpeedup),
				LastFailureReason:   SanitizeLiveSandboxReason(tk.LastFailureReason),
			})
		}
		if len(kernels) > 0 {
			out.TargetKernels = kernels
		}
	}

	if len(raw.RecentEvents) > 0 {
		start := 0
		if len(raw.RecentEvents) > forgerMaxLiveRecentEvents {
			start = len(raw.RecentEvents) - forgerMaxLiveRecentEvents
		}
		events := make([]worker.ModelDeploymentForgerLiveEvent, 0, len(raw.RecentEvents)-start)
		for i := start; i < len(raw.RecentEvents); i++ {
			ev := raw.RecentEvents[i]
			evType := strings.ToLower(strings.TrimSpace(ev.Event))
			if _, ok := canonicalLiveEventSet[evType]; !ok {
				evType = ""
			}
			var tsStr string
			if mt := ParseFlexibleMetaTime(ev.TS); mt != nil {
				tsStr = mt.UTC().Format(time.RFC3339)
			}
			var genPtr *int64
			if ev.Gen != nil {
				g := max(*ev.Gen, 0)
				genPtr = &g
			}
			events = append(events, worker.ModelDeploymentForgerLiveEvent{
				TS:      tsStr,
				Gen:     genPtr,
				Key:     sanitizeShortString(ev.Key, 256),
				Event:   evType,
				Status:  sanitizeShortString(ev.Status, 64),
				Speedup: sanitizeOptionalNonNegFloat64(ev.Speedup),
				Reason:  SanitizeLiveSandboxReason(ev.Reason),
			})
		}
		if len(events) > 0 {
			out.RecentEvents = events
		}
	}

	return nil
}

// SanitizeLiveSandboxReason extracts the first non-empty line, strips ANSI escape sequences and
// control characters, collapses whitespace, and caps output at 160 runes of valid UTF-8.
func SanitizeLiveSandboxReason(raw string) string {
	if raw == "" {
		return ""
	}
	cleaned := strings.ToValidUTF8(raw, "")
	cleaned = ansiEscapePattern.ReplaceAllString(cleaned, "")
	// Take first non-empty line so multi-line compiler traces or source snippets never pass through.
	firstLine := ""
	for _, line := range strings.Split(strings.ReplaceAll(cleaned, "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			firstLine = line
			break
		}
	}
	if firstLine == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(min(len(firstLine), forgerMaxSanitizedReasonLen))
	lastSpace := false
	runeCount := 0
	for _, r := range firstLine {
		if r == '\r' || r == '\n' || r == '\t' {
			r = ' '
		}
		if unicode.IsControl(r) {
			continue
		}
		if unicode.IsSpace(r) {
			if lastSpace || b.Len() == 0 {
				continue
			}
			lastSpace = true
			r = ' '
		} else {
			lastSpace = false
		}
		if runeCount >= forgerMaxSanitizedReasonLen {
			break
		}
		b.WriteRune(r)
		runeCount++
	}
	return strings.TrimSpace(b.String())
}

func sanitizeShortString(raw string, maxRunes int) string {
	if raw == "" {
		return ""
	}
	cleaned := strings.ToValidUTF8(raw, "")
	cleaned = ansiEscapePattern.ReplaceAllString(cleaned, "")
	var b strings.Builder
	runeCount := 0
	for _, r := range cleaned {
		if unicode.IsControl(r) {
			continue
		}
		if runeCount >= maxRunes {
			break
		}
		b.WriteRune(r)
		runeCount++
	}
	res := strings.TrimSpace(b.String())
	if !utf8.ValidString(res) {
		return strings.ToValidUTF8(res, "")
	}
	return res
}

func sanitizeNonNegFloat64(v float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	return v
}

func sanitizeOptionalNonNegFloat64(v *float64) *float64 {
	if v == nil || math.IsNaN(*v) || math.IsInf(*v, 0) || *v < 0 {
		return nil
	}
	val := *v
	return &val
}

func sanitizeOptionalUnitFloat64(v *float64) *float64 {
	if v == nil || math.IsNaN(*v) || math.IsInf(*v, 0) {
		return nil
	}
	val := clampNonNegFloat64(*v, 1)
	return &val
}

func clampNonNegFloat64(v, high float64) float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0
	}
	if v > high {
		return high
	}
	return v
}

// ParseFlexibleMetaTime parses an RFC3339/RFC3339Nano string or Unix seconds/milliseconds number.
func ParseFlexibleMetaTime(v any) *meta.Time {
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
		if math.IsNaN(tv) || math.IsInf(tv, 0) || tv <= 0 {
			return nil
		}
		if tv >= 1e11 {
			mt := meta.NewTime(time.UnixMilli(int64(tv)).UTC())
			return &mt
		}
		mt := meta.NewTime(time.Unix(int64(tv), 0).UTC())
		return &mt
	}
	return nil
}

// EvaluateForgerRoleAttention derives the closed-enum list of active warning and critical
// attention items for a role (capped at 16, deduplicated by code).
func EvaluateForgerRoleAttention(
	mdf *workercore.ModelDeploymentForger,
	_ *workercore.ModelDeploymentForgerRoleSpec,
	rs *workercore.ModelDeploymentForgerRoleStatus,
	live *worker.ModelDeploymentForgerLiveSandboxMetrics,
	now time.Time,
) []worker.ModelDeploymentForgerAttentionItem {
	if mdf == nil {
		return nil
	}
	seen := make(map[string]struct{}, 8)
	var items []worker.ModelDeploymentForgerAttentionItem
	add := func(severity, code, message string, observedAt *meta.Time) {
		if len(items) >= forgerMaxAttentionItems {
			return
		}
		if _, dup := seen[code]; dup {
			return
		}
		seen[code] = struct{}{}
		ts := observedAt.DeepCopy()
		if ts == nil && !now.IsZero() {
			t := meta.NewTime(now.UTC())
			ts = &t
		}
		items = append(items, worker.ModelDeploymentForgerAttentionItem{
			Severity:   severity,
			Code:       code,
			Message:    SanitizeLiveSandboxReason(message),
			ObservedAt: ts,
		})
	}

	condByType := make(map[string]struct {
		status  meta.ConditionStatus
		reason  string
		message string
		at      *meta.Time
	}, len(mdf.Status.Conditions))
	for i := range mdf.Status.Conditions {
		c := &mdf.Status.Conditions[i]
		var at *meta.Time
		if !c.LastTransitionTime.IsZero() {
			t := c.LastTransitionTime
			at = &t
		}
		condByType[c.Type] = struct {
			status  meta.ConditionStatus
			reason  string
			message string
			at      *meta.Time
		}{status: c.Status, reason: c.Reason, message: c.Message, at: at}
	}

	var lastGen *workercore.ModelDeploymentForgerGenerationStatus
	if rs != nil && len(rs.Generations) > 0 {
		lastGen = &rs.Generations[len(rs.Generations)-1]
	}

	// Critical alerts.
	if c, ok := condByType[workercore.ModelDeploymentForgerConditionTypeBlocked]; ok &&
		c.status == meta.ConditionTrue && c.reason == workercore.ModelDeploymentForgerReasonBudgetExhausted {
		add("critical", "BudgetExhausted", c.message, c.at)
	}
	if c, ok := condByType[workercore.ModelDeploymentForgerConditionTypeRunnerMisconfigured]; ok &&
		c.status == meta.ConditionTrue {
		add("critical", "RunnerMisconfigured", c.message, c.at)
	}
	if lastGen != nil && lastGen.Reason == workercore.ModelDeploymentForgerReasonCanarySLORegression {
		add("critical", "CanarySLORegression", lastGen.Message, lastGen.FinishedAt)
	}
	if lastGen != nil && lastGen.Reason == workercore.ModelDeploymentForgerReasonKernelNotDispatched {
		add("critical", "KernelNotDispatched", lastGen.Message, lastGen.FinishedAt)
	}
	if c, ok := condByType[workercore.ModelDeploymentForgerConditionTypeBound]; ok &&
		c.status == meta.ConditionFalse && c.reason == workercore.ModelDeploymentForgerReasonTargetNotFound {
		add("critical", "TargetNotFound", c.message, c.at)
	}
	if c, ok := condByType[workercore.ModelDeploymentForgerConditionTypeBound]; ok &&
		c.status == meta.ConditionFalse && c.reason == workercore.ModelDeploymentForgerReasonAlreadyBound {
		add("critical", "AlreadyBound", c.message, c.at)
	}
	if c, ok := condByType[workercore.ModelDeploymentForgerConditionTypeReady]; ok &&
		c.status == meta.ConditionFalse && c.reason == workercore.ModelDeploymentForgerReasonDegraded {
		// Scope Degraded to roles whose latest generation failed when any role failed, so healthy
		// sibling roles on a multi-role forger do not inherit a false-positive Degraded alert.
		anyRoleFailed := false
		for i := range mdf.Status.Roles {
			gens := mdf.Status.Roles[i].Generations
			if len(gens) > 0 && gens[len(gens)-1].Outcome == workercore.ModelDeploymentForgerGenerationOutcomeFailed {
				anyRoleFailed = true
				break
			}
		}
		if !anyRoleFailed || (lastGen != nil && lastGen.Outcome == workercore.ModelDeploymentForgerGenerationOutcomeFailed) {
			add("critical", "Degraded", c.message, c.at)
		}
	}
	if c, ok := condByType[workercore.ModelDeploymentForgerConditionTypeBlocked]; ok &&
		c.status == meta.ConditionTrue && c.reason == workercore.ModelDeploymentForgerReasonPinnedCapacityExceeded {
		add("critical", "PinnedCapacityExceeded", c.message, c.at)
	}

	// Warning alerts.
	if live != nil && live.Usage != nil && live.Usage.TokenBudget > 0 {
		ratio := float64(live.Usage.TotalTokens) / float64(live.Usage.TokenBudget)
		if ratio >= 0.80 {
			add("warning", "BudgetNearLimit",
				fmt.Sprintf("live token usage %d/%d (%.0f%%)", live.Usage.TotalTokens, live.Usage.TokenBudget, ratio*100),
				live.UpdatedAt)
		}
	}
	if (lastGen != nil && lastGen.Reason == workercore.ModelDeploymentForgerReasonSLOGapUnreachableByKernel) ||
		(live != nil && live.SLO != nil && live.SLO.AmdahlFeasible != nil && !*live.SLO.AmdahlFeasible) {
		msg := "single-GPU kernel specialization cannot close the remaining SLO gap"
		var at *meta.Time
		if lastGen != nil && lastGen.Reason == workercore.ModelDeploymentForgerReasonSLOGapUnreachableByKernel {
			if lastGen.Message != "" {
				msg = lastGen.Message
			}
			at = lastGen.FinishedAt
		} else if live != nil {
			at = live.UpdatedAt
		}
		add("warning", "SLOGapUnreachableByKernel", msg, at)
	}
	if lastGen != nil && lastGen.Reason == workercore.ModelDeploymentForgerReasonReopenBudgetExhausted {
		add("warning", "ReopenBudgetExhausted", lastGen.Message, lastGen.FinishedAt)
	}
	if c, ok := condByType[workercore.ModelDeploymentForgerConditionTypeBlocked]; ok && c.status == meta.ConditionTrue {
		switch c.reason {
		case workercore.ModelDeploymentForgerReasonSandboxQuotaPending:
			anyActiveSandbox := false
			for i := range mdf.Status.Roles {
				if mdf.Status.Roles[i].ActiveSandbox != nil &&
					mdf.Status.Roles[i].Phase == workercore.ModelDeploymentForgerRolePhaseForging {
					anyActiveSandbox = true
					break
				}
			}
			if !anyActiveSandbox || (rs != nil && rs.ActiveSandbox != nil && rs.Phase == workercore.ModelDeploymentForgerRolePhaseForging) {
				add("warning", "SandboxQuotaPending", c.message, c.at)
			}
		case workercore.ModelDeploymentForgerReasonKnowledgePackNotReady:
			add("warning", "KnowledgePackNotReady", c.message, c.at)
		case workercore.ModelDeploymentForgerReasonRolePaused:
			add("warning", "RolePaused", c.message, c.at)
		}
	}
	if live != nil && live.DecisionCalls >= 3 &&
		float64(live.DecisionFallbacks)/float64(live.DecisionCalls) >= 0.50 {
		add("warning", "HighDecisionFallbackRate",
			fmt.Sprintf("decision router fell back %d/%d calls", live.DecisionFallbacks, live.DecisionCalls),
			live.UpdatedAt)
	}
	if live != nil && live.CandidatesEvaluated >= 4 && live.CandidatesPassed == 0 {
		add("warning", "RepeatedEvalFailure",
			fmt.Sprintf("%d candidates evaluated with 0 passing", live.CandidatesEvaluated),
			live.UpdatedAt)
	}
	if live != nil && strings.TrimSpace(live.ScrapeError) != "" {
		add("warning", "ScrapeError", live.ScrapeError, live.UpdatedAt)
	}

	return items
}

// ComputeForgerCanaryProgress derives replacement-slot canary progress for a role from the target
// ModelDeployment's forger-window annotation, spec.rollout.sloGate, and sloState baseline.
func ComputeForgerCanaryProgress(
	mdf *workercore.ModelDeploymentForger,
	md *workercore.ModelDeployment,
	rs *workercore.ModelDeploymentForgerRoleStatus,
	now time.Time,
) *worker.ModelDeploymentForgerCanaryProgress {
	if mdf == nil || rs == nil {
		return nil
	}

	var windowSeconds int32
	if mdf.Spec.Rollout.SLOGate != nil && mdf.Spec.Rollout.SLOGate.ObservationWindowSeconds > 0 {
		windowSeconds = mdf.Spec.Rollout.SLOGate.ObservationWindowSeconds
	} else if mdf.Spec.Rollout.SLOGate != nil && mdf.Spec.Rollout.SLOGate.Enabled {
		windowSeconds = 60
	}

	var sampleCount int64
	var baseline *workercore.ModelDeploymentForgerGoodputBaseline
	if rs.SLOState != nil && rs.SLOState.PromotedGoodputBaseline != nil {
		baseline = rs.SLOState.PromotedGoodputBaseline
		sampleCount = baseline.SampleCount
	}

	// Check active forger-window annotation on the target ModelDeployment.
	if md != nil && md.Annotations != nil {
		if rawWin := strings.TrimSpace(md.Annotations[workercore.ModelDeploymentForgerWindowAnnotationKey]); rawWin != "" {
			var win workercore.ModelDeploymentForgerWindow
			if err := json.Unmarshal([]byte(rawWin), &win); err == nil {
				ownerMatches := win.OwnerUID == "" || win.OwnerUID == string(mdf.UID)
				if ownerMatches && win.Role == rs.Name && win.Phase == string(workercore.ModelDeploymentForgerRolePhasePromoting) {
					ws := windowSeconds
					if ws <= 0 && !win.StartedAt.IsZero() && !win.ExpiresAt.IsZero() && win.ExpiresAt.After(win.StartedAt.Time) {
						ws = int32(win.ExpiresAt.Sub(win.StartedAt.Time).Seconds())
					}
					var elapsed int64
					if !win.StartedAt.IsZero() && now.After(win.StartedAt.Time) {
						elapsed = int64(now.Sub(win.StartedAt.Time).Seconds())
					}
					return &worker.ModelDeploymentForgerCanaryProgress{
						Active:         true,
						WindowSeconds:  ws,
						ElapsedSeconds: elapsed,
						SampleCount:    sampleCount,
						Verdict:        "observing",
						ArtifactName:   rs.ActiveKernelArtifact,
					}
				}
			}
		}
	}

	if rs.Phase == workercore.ModelDeploymentForgerRolePhasePromoting {
		return &worker.ModelDeploymentForgerCanaryProgress{
			Active:        true,
			WindowSeconds: windowSeconds,
			SampleCount:   sampleCount,
			Verdict:       "observing",
			ArtifactName:  rs.ActiveKernelArtifact,
		}
	}

	var lastGen *workercore.ModelDeploymentForgerGenerationStatus
	if len(rs.Generations) > 0 {
		lastGen = &rs.Generations[len(rs.Generations)-1]
	}

	verdict := ""
	artifactName := rs.ActiveKernelArtifact
	if lastGen != nil {
		if artifactName == "" {
			artifactName = lastGen.ArtifactName
		}
		switch {
		case lastGen.Reason == workercore.ModelDeploymentForgerReasonCanarySLORegression ||
			lastGen.Reason == workercore.ModelDeploymentForgerReasonKernelNotDispatched:
			verdict = "fail"
		case strings.Contains(strings.ToLower(lastGen.Reason), "inconclusive"):
			verdict = "inconclusive"
		case lastGen.Outcome == workercore.ModelDeploymentForgerGenerationOutcomePromoted && baseline != nil:
			if baseline.ServingSLOMet {
				verdict = "pass"
			}
		}
	}

	if baseline == nil && verdict == "" && (mdf.Spec.Rollout.SLOGate == nil || !mdf.Spec.Rollout.SLOGate.Enabled) {
		return nil
	}

	return &worker.ModelDeploymentForgerCanaryProgress{
		Active:        false,
		WindowSeconds: windowSeconds,
		SampleCount:   sampleCount,
		Verdict:       verdict,
		ArtifactName:  artifactName,
	}
}
