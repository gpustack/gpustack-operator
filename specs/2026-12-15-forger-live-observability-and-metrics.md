# Spec: ModelDeploymentForger Live Observability, Prometheus Collector, and Grafana Dashboard

Status: Building
Blocked on: /my-plan -> /my-build implementation
Type: Feature

## Summary
Add real-time forging observability to `gpustack-operator` while keeping the operator passive and Prometheus-native. Run a bounded asynchronous poller across active `Phase == Forging` `ForgeSandbox` Pods backed by [`pkg/utils/datax`](../pkg/utils/datax/ring.go) (`datax.Snapshot` and poller-owned fixed-capacity `datax.RingBuffer`). Export low-cardinality `gpustack_forger_*` Prometheus gauges on `gpustack-operator-worker` `/metrics` (leader-gated to avoid HA duplicates), enrich the `v1.ModelDeploymentForgerMetrics` subresource with full SLO, kernel, dispatch, canary, attention, `cachedTokens`, and rolling-history fields, and ship a shared Grafana dashboard aligned to [`gpustack`](https://github.com/gpustack/gpustack) (`Prometheus 3.5.1`, `Grafana 12.2.4`) with standalone monitoring installation disabled by default.

## Motivation
### Goals
- **Real-time low-cardinality Prometheus metrics**: Complement existing post-hoc cluster-wide counters in [`pkg/worker/controllers/worker/model_deployment_forger_metrics.go`](../pkg/worker/controllers/worker/model_deployment_forger_metrics.go) with live gauges covering identity, phase, outer/inner generation, per-role live tokens, deployment-wide restart-safe cumulative tokens, token and wall-time budgets, phase durations, aggregated per-`op_family` speedup and GPU share, serving dispatch format hits and fallbacks, SLO targets vs observed baselines, and closed-enum attention alerts.
- **Non-blocking race-free scalable collection**: Decouple Prometheus `Collect()` from Pod HTTP scraping using a single-owner background poller publishing immutable snapshots via [`datax.Snapshot`](../pkg/utils/datax/snapshot.go), keeping `/metrics` fast and race-free under `go test -race`.
- **Short-window retention without Prometheus**: Retain rolling per-role metric samples in fixed-capacity [`datax.RingBuffer`](../pkg/utils/datax/ring.go) queues on every API replica (`NeedLeaderElection() == false`) so users without Prometheus still receive recent trend history via `/metrics`.
- **Enriched `v1.ModelDeploymentForgerMetrics` subresource**: Surface complete per-`localKernelKey` progress, `cachedTokens`, SLO comparison, `observedBottlenecks[]`, serving dispatch format counters, canary progress, all `conditions[]`, structured `attention[]`, re-sanitized sandbox `recentEvents[]`, and immutable `history[]` snapshots so [`forgevo`](https://github.com/gpustack/forgevo) CLI (`forgevo status`/`watch`) and K8s API callers share one unified aggregation layer.
- **Grafana alignment with safe defaults**: Ship a Grafana 12.2.4 dashboard JSON compatible with [`gpustack`](https://github.com/gpustack/gpustack) file provisioning (`/etc/dashboards`, `foldersFromFilesStructure: true`, default datasource `uid: prometheus`), and provide an opt-in standalone test profile (`Prometheus 3.5.1` and `Grafana 12.2.4`) disabled by default in production Helm charts.
- **Measurable success criteria**:
  1. `Collect()` performs zero HTTP requests, passes `prometheus.NewPedanticRegistry()`, and completes in `< 5 ms` p99 with 100 simulated `ModelDeploymentForger` roles.
  2. Exported Prometheus metrics use `forger_namespace` (no collision with `namespace`/`instance`/`job` under default `honor_labels: false`) and never contain `pod_name`, full `localKernelKey`, `artifact_name`, or free-text `reason` labels.
  3. Deployment-wide `gpustack_forger_cumulative_tokens{forger_namespace,forger,target,type}` derives from etcd-persisted `ModelDeploymentForger.status.usage` plus unbilled active sandbox live deltas (deduped by `PodUID` and generation), never double-counting multi-role forgers and never resetting to zero across operator restarts.
  4. Default `helm template` of `deploy/gpustack-operator/chart` renders zero Prometheus or Grafana workloads; enabling the standalone test opt-in renders `Prometheus 3.5.1` and `Grafana 12.2.4` under `global.imageRegistry` auto-loading the Forger dashboard.

### Non-Goals
- Adding an outbound Prometheus HTTP client or `--prometheus-url` query proxy inside `gpustack-operator` (Prometheus scrapes the operator passively; clients such as `forgevo watch --prometheus-url` query Prometheus directly).
- Introducing probabilistic approximation libraries (such as `github.com/nalgeon/unsure`) into core per-forger state tracking.
- Modifying `ForgeSandbox` [`NetworkPolicy`](../pkg/modelforger/networkpolicy.go) to expose port `9095` outside the configured operator namespace.
- Implementing the `forgevo :9095` emitter or `forgevo status`/`watch` terminal CLI (covered by the companion [`forgevo`](https://github.com/gpustack/forgevo) spec `2026-12-15-live-forging-observability`).
- Installing Prometheus or Grafana by default in production `gpustack-operator` deployments.

## Proposal
Extend `gpustack-operator` along four aligned components while keeping all existing APIs and counters backward-compatible:

1. **All-Replica Bounded Poller (`datax.Snapshot` + Poller-Owned `datax.RingBuffer`)**: Run a read-only poller on every worker replica (`NeedLeaderElection() == false`) watching `ModelDeploymentForger` and label-filtered sandbox Pods from informer caches. Poll `:9095/metrics?format=json` only for `Phase == Forging` roles with active sandbox Pods. The poller goroutine exclusively owns all `datax.RingBuffer` writes/pruning, copies each ring into an immutable `[]ModelDeploymentForgerHistorySample` slice, and publishes the round via [`datax.Snapshot`](../pkg/utils/datax/snapshot.go).
2. **Leader-Gated Low-Cardinality Prometheus Collector**: Register a `prometheus.Collector` on `gpustack-operator-worker` (exposed through [`deploy/gpustack-operator/chart/templates/worker/service.yaml`](../deploy/gpustack-operator/chart/templates/worker/service.yaml)) that emits live `gpustack_forger_*` gauge families only while the replica holds leader election (mirroring the `Exporting` gate in [`pkg/devicemanager/exporter/poller.go`](../pkg/devicemanager/exporter/poller.go)), preventing duplicate series when `worker.replicas > 1`.
3. **Additive `cachedTokens` + Enriched `v1.ModelDeploymentForgerMetrics` Subresource**: Add `cachedTokens` to usage types and ingest parsers, extend [`api/worker/v1/model_deployment_forger.metrics.go`](../api/worker/v1/model_deployment_forger.metrics.go) and [`pkg/worker/extensionapis/worker/model_deployment_forger.metrics.go`](../pkg/worker/extensionapis/worker/model_deployment_forger.metrics.go) additively, and re-sanitize untrusted `:9095` strings before serving.
4. **Shared Grafana Dashboard & Opt-In Standalone Test Stack**: Ship the Forger Grafana 12.2.4 dashboard JSON (`uid: prometheus`, `/etc/dashboards`) and an explicit opt-in standalone monitoring stack (`Prometheus 3.5.1`, `Grafana 12.2.4`) disabled by default.

### User Stories
#### Story 1
As a cluster operator or platform SRE, I want `gpustack-operator` to export real-time, low-cardinality, HA-safe Prometheus metrics for every `ModelDeploymentForger` (who is forging, phase, outer/inner generation, live per-role tokens, restart-safe deployment-wide cumulative tokens, SLO targets vs observed, per-`op_family` speedup, serving dispatch format hits, and attention alerts) so that Prometheus scrapes them cleanly and Grafana renders cluster-wide dashboards and alerts.
#### Story 2
As a cluster operator running without Prometheus, I want `gpustack-operator`'s `/metrics` subresource to retain short-window rolling history in bounded `datax.RingBuffer` queues on every worker replica alongside live progress, per-kernel details, conditions, and recent sandbox events so that `forgevo status` and `forgevo watch` work out of the box.
#### Story 3
As a `gpustack-operator` developer testing standalone without `gpustack`, I want an explicit opt-in Helm value to deploy version-aligned `Prometheus 3.5.1` and `Grafana 12.2.4` with the Forger dashboard preloaded while production installations keep both disabled by default.

### Shared Wire Contract (Pinned Across `gpustack-operator` and `forgevo`)

Both repositories pin the exact JSON keys, types, nullability, bounds, units, and enums below and validate them with an identical golden fixture checked into both test suites.

#### Contract A — `forgevo :9095/metrics?format=json` (Decoded by `gpustack-operator` Poller & Subresource)
Existing `:9095` fields stay unchanged. Additive fields decoded and re-sanitized (length-capped, control-char stripped, count-capped) by `gpustack-operator`:
- `target`: `{ engine, engineVersion, manufacturer, gpuArch, modelClass, role }`
- `coldStart`: `bool`
- `kbPacks`: `[]LiveKBPack` (max `16`: `{ name, version, origin }`), `kbPacksTruncated`: `bool`
- `budget`: `{ maxTotalTokens (*int64), priorTotalTokens (int64), remainingTotalTokens (*int64) }`
- `slo`: `{ metric, scope, sloFingerprint, targetRequestsPerSecond?, targetGenerationTokensPerSecond?, targetPromptTokensPerSecond?, ttftTargetMilliseconds?, itlTargetMilliseconds?, latencyQuantile?, maxErrorRate?, observedRequestsPerSecond?, observedGenerationTokensPerSecond?, observedPromptTokensPerSecond?, observedTtftMilliseconds?, observedItlMilliseconds?, observedErrorRate?, amdahlFeasible (*bool), optimizableShareRatio (*float64) }`
- `targetKernels`: `[]LiveTargetKernel` (max `32`: `{ localKernelKey, opFamily, gpuTimeSharePercent (float64 0..100), dslTier (string clamped to DSL_TIER_IDS triton_aot|tilelang|cuda_cpp_ptx|hip_cpp|tvm_aot|cute_dsl else ""), status, candidatesEvaluated, candidatesPassed, bestSpeedup, lastFailureReason }`)
- `recentEvents`: `[]LiveEvent` (max `20`: `{ ts (RFC3339), gen (*int64), key (string), event, status, speedup (*float64), reason (<=160 chars, first line sanitized) }`)

#### Contract B — `v1.ModelDeploymentForgerMetrics` Subresource (Additive JSON + Protobuf)
- **Top-level additions**: `modelName` (`string`, from target `ModelDeployment.spec.model.name`), `mode` (`string`), `suspend` (`bool`), `conditions` (`[]gpustack.Condition`).
- **Per-role additions**: `sloSpec` (`*workercore.ModelDeploymentForgerRoleSLOSpec`), `sloState` (`*workercore.ModelDeploymentForgerRoleSLOStatus`), `observedBottlenecks` (`[]workercore.ModelDeploymentForgerBottleneck`), `activeKernelArtifact` (`string`), `previousKernelArtifact` (`string`), `kernelDispatchByFormat` (`[]workercore.ModelDeploymentForgerArtifactFormatDispatch`), `canaryProgress` (`*ModelDeploymentForgerCanaryProgress` with JSON keys `active`, `windowSeconds`, `elapsedSeconds`, `sampleCount`, `verdict` ∈ `pass|fail|inconclusive|observing|""`, `artifactName`), `attention` (`[]ModelDeploymentForgerAttentionItem`, max `16`, with JSON keys `severity` ∈ `warning|critical`, `code`, `message`, `observedAt`), `historySource` (`"ring_buffer"` or `""`), `history` (`[]ModelDeploymentForgerHistorySample`, max `256` with JSON keys `timestamp`, `phase`, `runnerPhase`, `outerGeneration`, `innerGeneration`, `totalTokens`, `cumulativeTokens`, `bestSpeedup`, `sloMet` (`*bool`), `attentionCount`).
- **`liveSandbox` additions**: Preserve existing transformed fields (`runnerPhase`, flat `decisionMode/Calls/Fallbacks/LastAction`, `bestSpeedupByKey map[string]string`, `usage` now including `cachedTokens`) and add `target`, `coldStart (*bool)`, `kbPacks`, `kbPacksTruncated`, `budget`, `slo`, `targetKernels`, `recentEvents`.

### Core Features & Acceptance Criteria

#### Feature 1: All-Replica Bounded Poller with `datax.Snapshot` and Poller-Owned `datax.RingBuffer`
Add `pkg/worker/controllers/worker/model_deployment_forger_poller.go` following [`pkg/devicemanager/exporter/poller.go`](../pkg/devicemanager/exporter/poller.go):
- **HA execution (`NeedLeaderElection() == false`)**: Run on every worker replica so the aggregated `/metrics` subresource has warm live snapshots and `RingBuffer` history on any replica handling a request.
- **Active-only scraping with informer-backed Pod lookup**: List `ModelDeploymentForger` resources from the local informer cache and look up active sandbox Pods via a label-filtered Pod informer (avoiding per-Pod `APIReader.Get` fan-out). Reuse existing guards (`PodUID` match, skip `Succeeded`/`Failed`, `sandboxMetricsPortOf`).
- **Bounded concurrency and safety**: Cap concurrent HTTP scrapes at `8`, per-Pod timeout at `1.5s`, body cap at `1 MiB`, no redirects (`http.ErrUseLastResponse`), default poll interval `15s` (minimum `5s`).
- **Race-free `datax.RingBuffer` ownership**: The single poller goroutine is the **sole owner and writer** of the per-`(namespace, forger, role)` `*datax.RingBuffer[v1.ModelDeploymentForgerHistorySample]` map (`cap = 256`, appending one sample per poll cycle for every tracked role, pruning deleted forgers/roles each cycle). After each round, the poller copies each ring's `Data()` into an immutable slice inside `ForgerLiveRound` and publishes the round atomically via `datax.Snapshot[ForgerLiveRound]`. Readers (`Collect()` and subresource handler) read **only** `Snapshot.Load()` — zero concurrent `Push`/`Data` races.
- **Acceptance criteria**:
  - `go test -race` passes under concurrent polling, `Snapshot.Load()` reads, and forger deletions.
  - Polling 50 `Idle` roles and 4 `Forging` roles issues HTTP requests to only the 4 active sandbox Pods.
  - Deleting a `ModelDeploymentForger` prunes its `RingBuffer` entry on the next poll cycle.

#### Feature 2: Leader-Gated Low-Cardinality `gpustack_forger_*` Prometheus Collector
Add `pkg/worker/controllers/worker/model_deployment_forger_collector.go` registered alongside [`pkg/worker/controllers/worker/model_deployment_forger_metrics.go`](../pkg/worker/controllers/worker/model_deployment_forger_metrics.go):
- **Leader-gated emission & zero I/O in `Collect()`**: Read exclusively from informer caches and `poller.Snapshot()`. Emit live `gpustack_forger_*` families only while the worker replica holds leader election (`isLeader.Load()`), preventing duplicate time series when `worker.replicas > 1`.
- **Collision-free label hygiene**: Follow [`pkg/devicemanager/exporter/collector.go`](../pkg/devicemanager/exporter/collector.go) and leave Prometheus `honor_labels` at its default `false` by exporting `forger_namespace` (never `namespace`, `instance`, `job`, `pod_name`, full `localKernelKey`, `artifact_name`, or free-text `reason`).
- **Exact metric families (all `gauge` TYPE)**:
  - **Identity & Phase**:
    - `gpustack_forger_role_info{forger_namespace,forger,target,role,mode,engine,arch}` (`1`; `engine`/`arch` sourced stably from bound `ModelDeployment` / node metadata so labels do not churn when idle)
    - `gpustack_forger_cold_start{forger_namespace,forger,target,role}` (`0` or `1`, emitted when known)
    - `gpustack_forger_role_phase{forger_namespace,forger,target,role,phase}` (`0` or `1`, `phase` ∈ `Idle|Probing|Forging|Verifying|Publishing|Promoting`)
    - `gpustack_forger_sandbox_runner_phase{forger_namespace,forger,target,role,runner_phase}` (`0` or `1`, emitted when sandbox active)
  - **Outer & Inner Generations**:
    - `gpustack_forger_active_generation{forger_namespace,forger,target,role}`
    - `gpustack_forger_sandbox_generation{forger_namespace,forger,target,role}`
    - `gpustack_forger_sandbox_max_generations{forger_namespace,forger,target,role}`
  - **Tokens, Cost & Timing (Exact Integers)**:
    - `gpustack_forger_cumulative_tokens{forger_namespace,forger,target,type}` (**deployment-wide, NO `role` label**, `type` ∈ `input|output|reasoning|cached|total`): computed as `etcd status.usage` + sum of live tokens across active sandboxes whose `ActiveSandbox.PodUID` matches the snapshot's `PodUID` AND whose `activeGeneration` is not yet billed (`lastGeneration.generation < activeGeneration || lastGeneration.usage == nil`). Survives operator restarts without resetting or double-counting multi-role forgers.
    - `gpustack_forger_live_tokens{forger_namespace,forger,target,role,type}` (current active sandbox only)
    - `gpustack_forger_token_budget{forger_namespace,forger,target,role}` (effective per-Pod budget while sandbox is active; omitted when idle)
    - `gpustack_forger_live_cost_microusd{forger_namespace,forger,target,role}`
    - `gpustack_forger_phase_duration_seconds{forger_namespace,forger,target,role,stage}` (`stage` ∈ `wall|llm|eval|decision`)
    - `gpustack_forger_wall_time_budget_seconds{forger_namespace,forger,target,role}`
  - **Kernel Progress (Aggregated by Closed-Enum `op_family`)**:
    - Clamp `op_family` to forgevo's canonical 18 op families else `"other"`; aggregate multiple `localKernelKey`s sharing one `op_family` deterministically:
    - `gpustack_forger_kernel_share_ratio{forger_namespace,forger,target,role,op_family}` = `min(1, sum(gpuTimeSharePercent) / 100)`
    - `gpustack_forger_kernel_best_speedup{forger_namespace,forger,target,role,op_family}` = `max(bestSpeedup)`
    - `gpustack_forger_candidates_evaluated{forger_namespace,forger,target,role}`
    - `gpustack_forger_candidates_passed{forger_namespace,forger,target,role}`
  - **Serving Dispatch & Artifact Format (Closed Allowlist)**:
    - Clamp `artifact_format` to `python_source|device_aot` else `"other"`, sourced from `status.roles[].kernelDispatchByFormat`:
    - `gpustack_forger_serving_dispatch_hits{forger_namespace,forger,target,role,artifact_format}` (`forgedExecutions`)
    - `gpustack_forger_serving_dispatch_fallbacks{forger_namespace,forger,target,role,artifact_format,kind}` (`kind` ∈ `shape_mismatch|runtime_fallback`)
  - **SLO Target vs Observed**:
    - `gpustack_forger_slo_target{forger_namespace,forger,target,role,metric}` (`metric` ∈ `goodput_rps|gen_tps|prompt_tps|ttft_ms|itl_ms|error_rate`, emitted only for configured targets)
    - `gpustack_forger_slo_observed{forger_namespace,forger,target,role,metric}` (sourced from `sloState.promotedGoodputBaseline`; omitted when absent)
    - `gpustack_forger_slo_met{forger_namespace,forger,target,role}` (`0` or `1`; omitted when no baseline exists)
    - `gpustack_forger_slo_deficit_windows{forger_namespace,forger,target,role}`
    - `gpustack_forger_amdahl_optimizable_share_ratio{forger_namespace,forger,target,role}` (`0..1`)
  - **Actionable Attention Alerts (Closed-Enum `code`, Fixed `severity`, Emitted Only When Active)**:
    - `gpustack_forger_attention{forger_namespace,forger,target,role,severity,code}` (`1` when active):
      - `critical`: `BudgetExhausted`, `RunnerMisconfigured`, `CanarySLORegression`, `KernelNotDispatched`, `TargetNotFound`, `AlreadyBound`, `Degraded`, `PinnedCapacityExceeded`
      - `warning`: `BudgetNearLimit` (`live.totalTokens / tokenBudget >= 0.80`), `SLOGapUnreachableByKernel`, `ReopenBudgetExhausted`, `SandboxQuotaPending`, `KnowledgePackNotReady`, `RolePaused`, `HighDecisionFallbackRate` (`decisionCalls >= 3 && decisionFallbacks/decisionCalls >= 0.50`), `RepeatedEvalFailure` (`candidatesEvaluated >= 4 && candidatesPassed == 0`), `ScrapeError`
- **Acceptance criteria**:
  - Passes `prometheus.NewPedanticRegistry()` lint checks (no duplicate label sets when multiple kernel keys share an `op_family`).
  - Existing 12 `gpustack_forger_*` counters/histograms remain registered and unchanged.
  - Standby replica (`isLeader == false`) emits zero live `gpustack_forger_*` series; leader replica emits the exact single set.
  - Multi-role forger (Prefill + Decode) emits one deployment-wide `gpustack_forger_cumulative_tokens` series per `type` without double-counting, and dedupes at the generation billing boundary by `PodUID` and `activeGeneration`.

#### Feature 3: `cachedTokens` Accounting & Enriched `v1.ModelDeploymentForgerMetrics` Subresource
Extend [`api/worker/v1alpha1/model_deployment_forger.go`](../api/worker/v1alpha1/model_deployment_forger.go), [`api/worker/v1/model_deployment_forger.metrics.go`](../api/worker/v1/model_deployment_forger.metrics.go), `pkg/modelstore` usage ingest, and [`pkg/worker/extensionapis/worker/model_deployment_forger.metrics.go`](../pkg/worker/extensionapis/worker/model_deployment_forger.metrics.go), then regenerate via `make generate`:
- Add additive `cachedTokens *int64` (pointer with `omitempty` so explicit `0` serializes as `0` while legacy absent values stay omitted) to `ModelDeploymentForgerUsageSummary`, `ModelDeploymentForgerGenerationUsage`, `ModelDeploymentForgerModelUsage`, and `IngestUsageSummary` / `liveGenerationUsageFromIngest`.
- Implement every Contract B additive field on `v1.ModelDeploymentForgerMetrics`.
- Source `canaryProgress` from the target `ModelDeployment`'s `modeldeployment.gpustack.ai/forger-window` annotation (`startedAt`/`expiresAt`), `spec.rollout.sloGate.observationWindowSeconds`, and `sloState.promotedGoodputBaseline` (`sampleCount`, `servingSLOMet`).
- Re-sanitize untrusted `:9095` strings (`recentEvents[].reason`, `targetKernels[].lastFailureReason`) by stripping control characters, capping lengths (`<= 160`), and enforcing count caps (`<= 32` kernels, `<= 20` events, `<= 16` kbPacks).
- Reuse the poller's `datax.Snapshot` entry for `liveSandbox` (falling back to bounded direct scrape only when snapshot is missing or stale) and read immutable `history[]` directly from `datax.Snapshot`.
- **Acceptance criteria**:
  - Existing `model_deployment_forger_metrics_test.go` tests pass without breaking wire format.
  - Golden JSON fixture test validates Contract A decoding and Contract B serialization including `cachedTokens`, `history[]` JSON keys, and tri-state `sloMet`.

#### Feature 4: Shared Grafana Dashboard & Opt-In Standalone Test Monitoring Stack
- **Shared Grafana 12.2.4 Dashboard JSON**: Add `deploy/gpustack-operator/chart/files/dashboards/forger-live-observability.json` referencing default Prometheus datasource `uid: prometheus` and compatible with [`gpustack`](https://github.com/gpustack/gpustack)'s `/etc/dashboards` (`foldersFromFilesStructure: true`) file-provisioning model (documenting the copy/sync path into `gpustack`'s `/etc/dashboards/forger/`):
  - Variables: `$forger_namespace`, `$forger`, `$target`, `$role` (using `max by (...)` defensively on gauge panels).
  - Panels: Active Forgers table, Needs-Attention Alerts table, Outer & Inner Generation progress, Deployment-Wide Cumulative & Per-Role Live Token Spend (`short` SI unit → `K`/`M`/`B`/`T`), Token Budget % & Burn Rate, Cost (USD), Phase Duration Breakdown (`wall`/`llm`/`eval`/`decision`), Per-`op_family` Best Speedup & GPU Share, SLO Target vs Observed (`goodput_rps`, `gen_tps`, `ttft_ms`, `itl_ms`, `error_rate`), and Serving Dispatch Format Hits & Fallbacks.
- **Opt-In Standalone Monitoring Stack (Default OFF)**:
  - Add an explicitly disabled-by-default Helm value block (`observability.standaloneMonitoring.enabled: false`) under `deploy/gpustack-operator/chart/` deploying `prom/prometheus:v3.5.1` and `grafana/grafana:12.2.4` using `global.imageRegistry`.
  - Configure standalone Prometheus to scrape `gpustack-operator-worker` over HTTPS `:443` with proper `tls_config` (mounting CA or explicit dev-test `insecure_skip_verify: true`) and ServiceAccount bearer token auth, leaving `honor_labels: false` (default).
  - Configure standalone Grafana with datasource `uid: prometheus` and `/etc/dashboards` file provisioning mounting the Forger dashboard ConfigMap.
  - Update `values.yaml`, `values.schema.json`, and `README.md` via chart targets.
- **Acceptance criteria**:
  - Default `helm template` renders zero Prometheus or Grafana Deployments, Services, ServiceAccounts, or ConfigMaps.
  - Opt-in `helm template --set observability.standaloneMonitoring.enabled=true` renders valid manifests pinned to `v3.5.1` and `12.2.4` under `global.imageRegistry`.
  - `make lint chart` and `make lint docs` pass with zero errors.

### Notes / Constraints / Caveats
- **Go conventions**: Use `snake_case` filenames, accept interfaces and return concrete types, handle errors explicitly (never panic for control flow), keep comments plain and short with zero emoji or spec task IDs.
- **API compatibility**: Keep `v1alpha1` and `v1` additions strictly additive; run `make generate` after editing API structs.
- **Passive Prometheus architecture**: `gpustack-operator` never accepts a Prometheus URL or queries Prometheus; Prometheus scrapes the worker passively.
- **NetworkPolicy context**: `BuildSandboxIsolationNetworkPolicy` in [`pkg/modelforger/networkpolicy.go`](../pkg/modelforger/networkpolicy.go) is reconciled when `network-isolation-pod-cidrs` is set and restricts `:9095` ingress to the configured operator namespace (`gpustack-system` by default).
- **Multi-vendor neutrality**: Keep metric names, labels, dashboard titles, and docs vendor-neutral across all accelerator families.

### Boundaries
- **Always:**
  - Keep `datax.RingBuffer` single-writer inside the poller goroutine and publish immutable copies through `datax.Snapshot`.
  - Gate live Prometheus collector emission on leader election while running the read-only poller on all replicas.
  - Use `forger_namespace` on all new Prometheus metrics and leave `honor_labels: false`.
  - Keep standalone Prometheus/Grafana installation disabled by default.
  - Run `make generate`, `make lint`, `make lint chart`, `make lint docs`, and `go test -race` on all modified packages.
- **Ask first:**
  - Any breaking rename or removal of existing `v1.ModelDeploymentForgerMetrics` fields or `gpustack_forger_*` metric names.
  - Enabling Prometheus/Grafana by default in `deploy/gpustack-operator/chart/values.yaml`.
  - Adding new third-party Go module dependencies.
- **Never:**
  - Scrape `ForgeSandbox` Pods synchronously inside Prometheus `Collect()`.
  - Call `RingBuffer.Data()` or `DropWhile()` concurrently with `Push()` from another goroutine.
  - Add outbound Prometheus client or user-controlled URL fetching inside `gpustack-operator`.
  - Export `pod_name`, full `localKernelKey`, `artifact_name`, or arbitrary error strings as Prometheus labels.

### Risks and Mitigations
- **Multi-role double-counting or billing-boundary jitter on cumulative tokens** → Emit `gpustack_forger_cumulative_tokens` without `role`, dedupe live sandbox addition by `PodUID` and unbilled `activeGeneration`, and declare TYPE `gauge`.
- **Cardinality explosion or duplicate `op_family` series dropped under `ContinueOnError`** → Clamp `op_family` and `artifact_format` to closed allowlists, aggregate `share_ratio` (`min(1, sum)`) and `best_speedup` (`max`) per `op_family`, and verify with `prometheus.NewPedanticRegistry()`.
- **HA duplicate series or cold standby `/metrics` responses** → Run poller on all replicas (`NeedLeaderElection() == false`) while gating live Prometheus emission on leader election.
- **`datax.RingBuffer` data races** → Enforce single-goroutine ownership inside the poller and publish immutable history slices via `datax.Snapshot`.
- **Untrusted `:9095` payload injection** → Re-sanitize reason strings (control chars, length cap) and cap slice sizes in the operator decoder.

## Design Details
### Commands
```sh
make generate
make build
make test
make lint
make lint chart
make lint docs
```

### Project Structure
- [`api/worker/v1alpha1/model_deployment_forger.go`](../api/worker/v1alpha1/model_deployment_forger.go) — Additive `cachedTokens` on usage types.
- [`api/worker/v1/model_deployment_forger.metrics.go`](../api/worker/v1/model_deployment_forger.metrics.go) — Additive Contract B subresource types (`modelName`, `mode`, `suspend`, `conditions`, `sloSpec`, `sloState`, `observedBottlenecks`, `kernelDispatchByFormat`, `canaryProgress`, `attention`, enriched `liveSandbox`, `history[]`, `historySource`) plus generated deepcopy/proto/OpenAPI.
- `pkg/worker/controllers/worker/model_deployment_forger_poller.go` *(new)* — All-replica bounded async poller using [`pkg/utils/datax/snapshot.go`](../pkg/utils/datax/snapshot.go) and poller-owned [`pkg/utils/datax/ring.go`](../pkg/utils/datax/ring.go).
- `pkg/worker/controllers/worker/model_deployment_forger_collector.go` *(new)* — Leader-gated low-cardinality `prometheus.Collector` emitting `gpustack_forger_*` gauges from informer caches + `datax.Snapshot`.
- [`pkg/worker/controllers/worker/model_deployment_forger_metrics.go`](../pkg/worker/controllers/worker/model_deployment_forger_metrics.go) — Retain existing 12 counters/histograms and wire collector registration.
- [`pkg/worker/extensionapis/worker/model_deployment_forger.metrics.go`](../pkg/worker/extensionapis/worker/model_deployment_forger.metrics.go) — Assemble Contract B `v1.ModelDeploymentForgerMetrics` from CRD status, `datax.Snapshot` (with bounded fallback scrape), and immutable `history[]`.
- `deploy/gpustack-operator/chart/files/dashboards/forger-live-observability.json` *(new)* — Shared Grafana 12.2.4 dashboard JSON (`uid: prometheus`, `/etc/dashboards`).
- `deploy/gpustack-operator/chart/templates/` & `values.yaml` / `values.schema.json` — Opt-in standalone `Prometheus 3.5.1` + `Grafana 12.2.4` test manifests (default OFF).
- `docs/modules/model-deployment/forger.md` & `docs/reference/model-deployment-forger-internals.md` — Update observability and Prometheus metric documentation.

### Code Style
Follow `gpustack-operator` Go conventions (`snake_case` filenames, poller-owned `datax.RingBuffer`, `datax.Snapshot` immutable reads, collision-free Prometheus labels) as in [`pkg/devicemanager/exporter/collector.go`](../pkg/devicemanager/exporter/collector.go) and [`pkg/utils/datax/ring.go`](../pkg/utils/datax/ring.go):

```go
type forgerHistoryKey struct {
	Namespace string
	Forger    string
	Role      string
}

type ForgerLiveRound struct {
	CollectedAt time.Time
	Sandboxes   map[forgerHistoryKey]*v1.ModelDeploymentForgerLiveSandboxMetrics
	Histories   map[forgerHistoryKey][]v1.ModelDeploymentForgerHistorySample
}
```

### Implementation Plan

Environment: local Go/Helm/Hugo toolchain in this checkout (API code generation uses the `$HOME/.gpustack-gen/gpustack.ai/gpustack` worktree recipe when running from a git worktree).

- [x] **T1 · Additive `cachedTokens` and Contract B API types + code generation**
      Blocked by: None
      Owns: `api/worker/v1alpha1/model_deployment_forger.go`, `api/worker/v1/model_deployment_forger.metrics.go`, `api/**/zz_generated.*`, `api/**/generated.*`, `pkg/modelstore/usage.go`, `pkg/modelstore/usage_test.go`, `pkg/worker/controllers/worker/model_deployment_forger_status.go`, `pkg/worker/controllers/worker/model_deployment_forger_metrics.go`, `pkg/worker/controllers/worker/model_deployment_forger_usage_netpol_test.go`
      Gate: review
      Acceptance: `cachedTokens *int64` (`omitempty`) is wired across `v1alpha1` usage types, `pkg/modelstore` ingest/normalization, controller accumulation, and `gpustack_forger_llm_tokens_total`; all Contract B additive types and fields exist on `v1.ModelDeploymentForgerMetrics` with protobuf tags and clean API descriptions; `make generate` produces clean deepcopy/proto/OpenAPI/CRD artifacts.
      Verify: `go test -race ./pkg/modelstore -run TestParseIngestUsageSummary && go test -race ./pkg/worker/controllers/worker -run TestModelDeploymentForger_TwoLayerUsageBillingAndIdempotency`

- [x] **T2 · All-replica bounded poller, Contract A decoder, and poller-owned `datax.RingBuffer`**
      Blocked by: T1
      Owns: `pkg/worker/controllers/worker/model_deployment_forger_poller.go`, `pkg/worker/controllers/worker/model_deployment_forger_poller_test.go`
      Gate: review
      Acceptance: `ModelDeploymentForgerPoller` implements `NeedLeaderElection() == false`, lists `ModelDeploymentForger` and label-filtered sandbox Pods from informer caches, scrapes only `Phase == Forging` active sandboxes with concurrency cap `8`, `1.5s` timeout, `1 MiB` body cap, and no redirects; single poller goroutine owns per-`(namespace, forger, role)` `datax.RingBuffer` (`cap = 256`), prunes deleted entries, publishes immutable `ForgerLiveRound` snapshots via `datax.Snapshot`; Contract A decoder re-sanitizes reasons (`<= 160` chars, control chars stripped), clamps `dslTier`, and caps slices (`16` packs, `32` kernels, `20` events).
      Verify: `go test -race ./pkg/worker/controllers/worker -run TestModelDeploymentForgerPoller`

- [x] **T3 · Leader-gated low-cardinality `gpustack_forger_*` Prometheus collector**
      Blocked by: T2
      Owns: `pkg/worker/controllers/worker/model_deployment_forger_collector.go`, `pkg/worker/controllers/worker/model_deployment_forger_collector_test.go`, `pkg/worker/controllers/worker/model_deployment_forger.go`, `pkg/worker/controllers/worker/model_deployment_forger_metrics.go`
      Gate: review
      Acceptance: `ModelDeploymentForgerCollector` reads solely from informer caches and `poller.Snapshot()` (zero HTTP I/O in `Collect()`), gates live emission on leader election, exports all Contract C gauge families using `forger_namespace` with closed-enum `op_family`/`artifact_format`/`code` allowlists, emits deployment-wide `gpustack_forger_cumulative_tokens` without `role` deduped by `PodUID` and unbilled `activeGeneration`, passes `prometheus.NewPedanticRegistry()`, and completes `< 5 ms` p99 for 100 roles.
      Verify: `go test -race ./pkg/worker/controllers/worker -run TestModelDeploymentForgerCollector`

- [x] **T4 · Enriched `v1.ModelDeploymentForgerMetrics` subresource and golden wire-contract fixtures**
      Blocked by: T2
      Owns: `pkg/worker/extensionapis/worker/model_deployment_forger.metrics.go`, `pkg/worker/extensionapis/worker/model_deployment_forger_metrics_test.go`, `pkg/worker/extensionapis/worker/testdata/**`
      Acceptance: `ModelDeploymentForgerMetricsHandler` serves all Contract B fields (`modelName`, `mode`, `suspend`, `conditions`, `sloSpec`, `sloState`, `observedBottlenecks`, `activeKernelArtifact`, `previousKernelArtifact`, `kernelDispatchByFormat`, `canaryProgress`, `attention`, enriched `liveSandbox`, `historySource`, `history[]`), reuses `poller.Snapshot()` with bounded fallback scrape when missing/stale, and golden JSON fixture tests verify Contract A decoding and Contract B serialization (including `cachedTokens` explicit `0` vs omitted and tri-state `sloMet`).
      Verify: `go test -race ./pkg/worker/extensionapis/worker -run TestModelDeploymentForgerMetrics`

- [x] **T5 · Shared Grafana 12.2.4 dashboard and opt-in standalone monitoring Helm chart**
      Blocked by: T3
      Owns: `deploy/gpustack-operator/chart/files/dashboards/forger-live-observability.json`, `deploy/gpustack-operator/chart/templates/monitoring/**`, `deploy/gpustack-operator/chart/templates/_helpers.tpl`, `deploy/gpustack-operator/chart/values.yaml`, `deploy/gpustack-operator/chart/values.schema.json`, `deploy/gpustack-operator/chart/README.md`, `deploy/gpustack-operator/chart/ci/test-standalone-monitoring.sh`, `hack/lint.sh`
      Acceptance: Grafana 12.2.4 dashboard JSON (`uid: prometheus`, `/etc/dashboards`) covers all Contract C panels with `$forger_namespace`/`$forger`/`$target`/`$role` variables and defensive `max by (...)` queries; `observability.standaloneMonitoring.enabled` defaults to `false` rendering zero Prometheus/Grafana objects; enabling it renders `prom/prometheus:v3.5.1` (HTTPS `:443` scrape of worker with bearer auth, `honor_labels: false`) and `grafana/grafana:12.2.4` under `global.imageRegistry` auto-loading the Forger dashboard; `make generate chart` and `make lint chart` pass.
      Verify: `make lint chart`

- [ ] **T6 · Observability documentation, spec closure, and full local readiness gate**
      Blocked by: T4, T5
      Owns: `docs/modules/model-deployment/forger.md`, `docs/reference/model-deployment-forger-internals.md`, `specs/2026-12-15-forger-live-observability-and-metrics.md`
      Acceptance: `docs/modules/model-deployment/forger.md` and `docs/reference/model-deployment-forger-internals.md` document live observability metrics, Prometheus gauge families, Grafana dashboard provisioning, opt-in standalone monitoring, and enriched `/metrics` wire contracts; `docs/README.md` stays synchronized; spec `Status:` advances to `Shipped` with all tasks checked; `make generate`, `make build`, `go test -race`, `make lint`, `make lint chart`, and `make lint docs` all pass.
      Verify: `make lint docs`

### Test Plan
[x] I/we understand the owners of the involved components may require updates to existing tests to make this
code solid enough prior to committing the changes necessary to implement this enhancement.

#### Prerequisite testing updates
- Extend `pkg/modelstore/usage_test.go` and `pkg/worker/controllers/worker/model_deployment_forger_usage_netpol_test.go` to cover optional `cachedTokens` (explicit `0`, positive accumulation, and omitted `nil` preservation) while keeping all existing billing tests green.

#### Unit tests
- `pkg/modelstore`: `2026-12-15` - `>= 85%` (`TestParseIngestUsageSummary` covering `cachedTokens` nil vs `0` vs positive, per-model merge, overflow folding)
- `pkg/worker/controllers/worker`: `2026-12-15` - `>= 80%` on new poller/collector files (`TestModelDeploymentForgerPoller` covering active-only scraping across 50 Idle + 4 Forging roles, bounded concurrency, 1 MiB cap, `RingBuffer` capacity 256, deletion pruning, `-race` concurrent reads, Contract A sanitization/clamping; `TestModelDeploymentForgerCollector` covering `prometheus.NewPedanticRegistry()`, leader vs standby gating, `forger_namespace` label hygiene, multi-role `gpustack_forger_cumulative_tokens` PodUID/generation billing-boundary dedupe, per-`op_family` aggregation, `artifact_format` clamping, SLO target/observed/met, all attention rules, and `< 5 ms` p99 latency across 100 roles)
- `pkg/worker/extensionapis/worker`: `2026-12-15` - `>= 85%` (`TestModelDeploymentForgerMetrics` covering existing live/idle/error behavior, poller snapshot reuse + stale fallback, `canaryProgress` from `forger-window`, `attention[]`, `history[]` + `historySource`, and Contract A / Contract B golden JSON fixture round-trips)
- `deploy/gpustack-operator/chart`: `2026-12-15` - chart render tests (`deploy/gpustack-operator/chart/ci/test-standalone-monitoring.sh` asserting zero Prometheus/Grafana manifests by default and pinned `v3.5.1`/`12.2.4` under `global.imageRegistry` when enabled)

#### Integration tests
- Cross-repo integration verification between `gpustack-operator` (`feat-forger-live-observability`) and `forgevo` (`feat-live-forging-observability`) validating Contract A (`:9095`), Contract B (`/metrics` subresource), and Contract C (Prometheus series) using pinned golden wire fixtures and live scrape tests; coordinated externally after local readiness gates pass.

#### e2e tests
- Not required for this local readiness gate; standalone Helm chart rendering (`test-standalone-monitoring.sh`, `make lint chart`), `prometheus.NewPedanticRegistry()` collector verification, and `httptest`-backed poller/subresource tests cover all operator contracts deterministically without a live cluster. Full in-cluster chart/e2e verification remains available via `gpustack-operator-chart-e2e` and `gpustack-operator-e2e`.

## Alternatives
1. **Query Prometheus from inside `gpustack-operator` (`--prometheus-url` on the operator)**: Rejected. Adding an outbound Prometheus HTTP client introduces SSRF and credential-management complexity inside the cluster control plane and departs from the passive Kubernetes Prometheus scrape model. Clients (`forgevo status`/`watch`) query Prometheus directly instead.
2. **Use `github.com/nalgeon/unsure` probabilistic sketches (`bloom`/`hll`/`topk`/`tdigest`) for core per-forger state**: Rejected. Active GPU sandboxes are bounded by physical accelerators and Kueue admission, and operators require exact generations, budgets, and attention alerts. Poller-owned `datax.RingBuffer` plus low-cardinality Prometheus labels bound memory and TSDB growth deterministically with zero external dependency.
3. **Synchronous HTTP fan-out inside Prometheus `Collect()`**: Rejected. One slow or wedged sandbox Pod would stall `/metrics` scrapes across the entire worker control plane.
4. **Install Prometheus and Grafana by default in `gpustack-operator` Helm chart**: Rejected. Production `gpustack` clusters already provide their own Prometheus and Grafana stack; installing duplicates creates port, resource, and lifecycle conflicts.

## Open Questions
- None.
