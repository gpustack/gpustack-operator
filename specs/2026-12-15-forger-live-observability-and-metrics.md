# Spec: ModelDeploymentForger Live Observability, Prometheus Collector, and Grafana Dashboard

Status: Specified
Type: Feature

## Summary
Add real-time forging observability to `gpustack-operator` while keeping the operator passive and Prometheus-native. Run a bounded asynchronous poller over active `Phase == Forging` `ForgeSandbox` Pods backed by [`pkg/utils/datax`](../pkg/utils/datax/ring.go) (`datax.Snapshot` and fixed-capacity per-role `datax.RingBuffer`). Export low-cardinality `gpustack_forger_*` Prometheus gauges and counters on `gpustack-operator-worker` `/metrics`, enrich the `v1.ModelDeploymentForgerMetrics` subresource with full SLO, kernel, dispatch, canary, attention, and rolling-history fields, and ship a shared Grafana dashboard aligned to [`gpustack`](https://github.com/gpustack/gpustack) (`Prometheus 3.5.1`, `Grafana 12.2.4`) with standalone monitoring installation disabled by default.

## Motivation
### Goals
- **Real-time low-cardinality Prometheus metrics**: Replace the gap left by existing post-hoc cluster-wide counters in [`pkg/worker/controllers/worker/model_deployment_forger_metrics.go`](../pkg/worker/controllers/worker/model_deployment_forger_metrics.go) with live per-role gauges (identity, phase, outer/inner generation, live and restart-safe cumulative tokens, token/wall-time budgets, phase durations, per-`op_family` speedup and GPU share, serving dispatch format hits/fallbacks, SLO targets vs observed baselines, and closed-enum attention alerts).
- **Non-blocking scalable collection**: Decouple Prometheus `Collect()` from Pod HTTP scraping using a bounded background poller and `datax.Snapshot`, keeping `/metrics` fast and deterministic even under high forger counts.
- **Short-window retention without Prometheus**: Retain rolling per-role metric samples in fixed-capacity `datax.RingBuffer` queues so users without Prometheus still receive recent trend history via `/metrics`.
- **Enriched `v1.ModelDeploymentForgerMetrics` subresource**: Surface complete per-`localKernelKey` progress, SLO comparison, `observedBottlenecks[]`, serving dispatch format counters, canary progress, all `conditions[]`, structured `attention[]`, sandbox `recentEvents[]`, and `datax.RingBuffer` `history[]` so [`forgevo`](https://github.com/gpustack/forgevo) CLI (`forgevo status`/`watch`) and K8s API callers share one unified aggregation layer.
- **Grafana alignment with safe defaults**: Ship a Grafana dashboard JSON compatible with [`gpustack`](https://github.com/gpustack/gpustack) file provisioning (`/etc/dashboards`, `foldersFromFilesStructure: true`, default datasource `uid: prometheus`), and provide an opt-in standalone test profile (`Prometheus 3.5.1` and `Grafana 12.2.4`) that stays disabled by default in production Helm charts.
- **Measurable success criteria**:
  1. `Collect()` performs zero HTTP requests and completes in `< 5 ms` p99 with 100 simulated `ModelDeploymentForger` roles.
  2. Exported Prometheus metrics contain zero `instance`, `job`, `pod_name`, full `localKernelKey`, `artifact_name`, or free-text `reason` labels.
  3. `gpustack_forger_cumulative_tokens` derives from etcd-persisted `ModelDeploymentForger.status.usage` plus live sandbox delta so totals never drop to zero across operator restarts.
  4. Default `helm template` of `deploy/gpustack-operator/chart` renders zero Prometheus or Grafana workloads; enabling the standalone test opt-in renders `prom/prometheus:v3.5.1` and `grafana/grafana:12.2.4` auto-loading the Forger dashboard.

### Non-Goals
- Adding an outbound Prometheus HTTP client or `--prometheus-url` query proxy inside `gpustack-operator` (Prometheus scrapes the operator passively; clients such as `forgevo watch --prometheus-url` query Prometheus directly).
- Introducing probabilistic approximation libraries (such as `github.com/nalgeon/unsure`) into core per-forger state tracking.
- Modifying `ForgeSandbox` [`NetworkPolicy`](../pkg/modelforger/networkpolicy.go) to expose port `9095` outside `gpustack-system`.
- Implementing the `forgevo :9095` emitter or `forgevo status`/`watch` terminal CLI (covered by the companion [`forgevo`](https://github.com/gpustack/forgevo) spec `2026-12-15-live-forging-observability`).
- Installing Prometheus or Grafana by default in production `gpustack-operator` deployments.

## Proposal
Extend `gpustack-operator` along four aligned components without breaking existing APIs or metrics:

1. **Bounded Asynchronous Sandbox Poller (`datax.Snapshot` + `datax.RingBuffer`)**: Watch `ModelDeploymentForger` objects from the controller informer cache and poll `:9095/metrics?format=json` only for roles in `Phase == Forging` with an active sandbox Pod. Publish each poll round atomically to a [`datax.Snapshot`](../pkg/utils/datax/snapshot.go) and append compact trend points to per-`(namespace, forger, role)` fixed-capacity [`datax.RingBuffer`](../pkg/utils/datax/ring.go) queues.
2. **Low-Cardinality Prometheus Collector**: Register a `prometheus.Collector` on `gpustack-operator-worker` (exposed through [`deploy/gpustack-operator/chart/templates/worker/service.yaml`](../deploy/gpustack-operator/chart/templates/worker/service.yaml)) that reads only the informer cache and `datax.Snapshot`, emitting the canonical `gpustack_forger_*` metric set.
3. **Enriched `v1.ModelDeploymentForgerMetrics` Subresource**: Extend [`api/worker/v1/model_deployment_forger.metrics.go`](../api/worker/v1/model_deployment_forger.metrics.go) and [`pkg/worker/extensionapis/worker/model_deployment_forger.metrics.go`](../pkg/worker/extensionapis/worker/model_deployment_forger.metrics.go) additively to return complete control-plane context, enriched live sandbox fields, structured attention items, and `datax.RingBuffer` rolling history.
4. **Shared Grafana Dashboard & Opt-In Standalone Test Stack**: Ship the Forger Grafana dashboard JSON (`uid: prometheus`, `/etc/dashboards`) and an explicit opt-in standalone monitoring stack (`Prometheus 3.5.1`, `Grafana 12.2.4`) disabled by default.

### User Stories
#### Story 1
As a cluster operator or platform SRE, I want `gpustack-operator` to export real-time, low-cardinality Prometheus metrics for every `ModelDeploymentForger` (who is forging, phase, outer/inner generation, live and restart-safe cumulative tokens, SLO targets vs observed, per-`op_family` speedup, serving dispatch format hits, and attention alerts) so that Prometheus scrapes them cleanly and Grafana renders cluster-wide dashboards and alerts.
#### Story 2
As a cluster operator running without Prometheus, I want `gpustack-operator`'s `/metrics` subresource to retain short-window rolling history in bounded `datax.RingBuffer` queues alongside live progress, per-kernel details, conditions, and recent sandbox events so that `forgevo status` and `forgevo watch` work out of the box.
#### Story 3
As a `gpustack-operator` developer testing standalone without `gpustack`, I want an explicit opt-in flag to deploy version-aligned `Prometheus 3.5.1` and `Grafana 12.2.4` with the Forger dashboard preloaded while production installations keep both disabled by default.

### Core Features & Acceptance Criteria

#### Feature 1: Bounded Async Poller with `datax.Snapshot` and `datax.RingBuffer`
Add a runnable poller component under `pkg/worker/controllers/worker/` following the same pattern as [`pkg/devicemanager/exporter/poller.go`](../pkg/devicemanager/exporter/poller.go):
- **Active-only scraping**: List `ModelDeploymentForger` resources from the local informer cache; issue HTTP `GET http://<podIP>:<port>/metrics?format=json` ONLY for roles where `Phase == Forging` and `ActiveSandbox.PodName != ""`.
- **Bounded concurrency and timeouts**: Cap concurrent sandbox scrapes at `8`, per-Pod HTTP timeout at `1.5s`, payload read cap at `1 MiB`, and default poll interval at `15s` (configurable via flag/setting, minimum `5s`). Never follow HTTP redirects (`http.ErrUseLastResponse`).
- **Lock-free read publication**: Store the latest complete poll round in `datax.Snapshot[ForgerLiveRound]`.
- **Fixed-capacity local retention**: Maintain per-`(namespace, forger, role)` `*datax.RingBuffer[ForgerHistorySample]` with fixed capacity `256` (~64 minutes at 15s polling). Each sample records `timestamp`, `phase`, `runnerPhase`, `outerGeneration`, `innerGeneration`, `totalTokens`, `cumulativeTokens`, `bestSpeedup`, `sloMet`, and `attentionCount`.
- **Pruning**: Remove `RingBuffer` entries for deleted `ModelDeploymentForger` objects or removed roles on each poll cycle so memory stays strictly bounded by active CRDs.
- **Acceptance criteria**:
  - `go test -race` passes under concurrent polling, `Snapshot.Load()`, and `RingBuffer.Data()` reads.
  - Polling 50 `Idle` roles and 4 `Forging` roles issues HTTP requests to only the 4 active sandbox Pods.
  - Deleting a `ModelDeploymentForger` removes its `RingBuffer` entry on the next cycle.

#### Feature 2: Low-Cardinality `gpustack_forger_*` Prometheus Collector
Register a new `prometheus.Collector` on `gpustack-operator-worker` alongside existing collectors in [`pkg/worker/controllers/worker/model_deployment_forger_metrics.go`](../pkg/worker/controllers/worker/model_deployment_forger_metrics.go), following label hygiene in [`pkg/devicemanager/exporter/collector.go`](../pkg/devicemanager/exporter/collector.go) (never using reserved `instance` or `job` labels):
- **Zero I/O in `Collect()`**: Read exclusively from the `ModelDeploymentForger` informer cache and `poller.Snapshot()`.
- **Canonical low-cardinality metric families** (base labels `{namespace,forger,target,role}`):
  - **Identity & Phase**:
    - `gpustack_forger_role_info{namespace,forger,target,role,mode,engine,arch,cold_start}` (`1`)
    - `gpustack_forger_role_phase{namespace,forger,target,role,phase}` (`0` or `1`, `phase` ∈ `Idle|Probing|Forging|Verifying|Publishing|Promoting`)
    - `gpustack_forger_sandbox_runner_phase{namespace,forger,target,role,runner_phase}` (`0` or `1`, `runner_phase` ∈ `startup|architect|diagnostician|implementer|eval|decision|publish|completed`)
  - **Outer & Inner Generations**:
    - `gpustack_forger_active_generation{namespace,forger,target,role}`
    - `gpustack_forger_sandbox_generation{namespace,forger,target,role}`
    - `gpustack_forger_sandbox_max_generations{namespace,forger,target,role}`
  - **Tokens, Cost & Timing (Exact Integers)**:
    - `gpustack_forger_live_tokens{namespace,forger,target,role,type}` (`type` ∈ `input|output|reasoning|cached|total`)
    - `gpustack_forger_cumulative_tokens{namespace,forger,target,role,type}` (etcd `status.usage` + live active sandbox tokens so totals never drop on operator restart)
    - `gpustack_forger_token_budget{namespace,forger,target,role}`
    - `gpustack_forger_live_cost_microusd{namespace,forger,target,role}`
    - `gpustack_forger_phase_duration_seconds{namespace,forger,target,role,stage}` (`stage` ∈ `wall|llm|eval|decision`)
    - `gpustack_forger_wall_time_budget_seconds{namespace,forger,target,role}`
  - **Kernel Progress (Closed-Enum `op_family` Only)**:
    - `gpustack_forger_kernel_share_ratio{namespace,forger,target,role,op_family}` (`0..1`)
    - `gpustack_forger_kernel_best_speedup{namespace,forger,target,role,op_family}`
    - `gpustack_forger_candidates_evaluated{namespace,forger,target,role}`
    - `gpustack_forger_candidates_passed{namespace,forger,target,role}`
  - **Serving Dispatch & Artifact Format**:
    - `gpustack_forger_serving_dispatch_hits{namespace,forger,target,role,artifact_format}`
    - `gpustack_forger_serving_dispatch_fallbacks{namespace,forger,target,role,artifact_format,kind}` (`kind` ∈ `shape_mismatch|runtime_fallback`)
  - **SLO Target vs Observed**:
    - `gpustack_forger_slo_target{namespace,forger,target,role,metric}` (`metric` ∈ `goodput_rps|gen_tps|prompt_tps|ttft_ms|itl_ms|error_rate`)
    - `gpustack_forger_slo_observed{namespace,forger,target,role,metric}`
    - `gpustack_forger_slo_met{namespace,forger,target,role}` (`0` or `1`)
    - `gpustack_forger_slo_deficit_windows{namespace,forger,target,role}`
    - `gpustack_forger_amdahl_optimizable_share_ratio{namespace,forger,target,role}` (`0..1`)
  - **Actionable Attention Alerts (Closed-Enum `code`)**:
    - `gpustack_forger_attention{namespace,forger,target,role,severity,code}` (`1` when active; `severity` ∈ `warning|critical`; `code` ∈ `BudgetExhausted|BudgetNearLimit|RunnerMisconfigured|CanarySLORegression|KernelNotDispatched|SLOGapUnreachable|SandboxQuotaPending|KnowledgePackNotReady|PinnedCapacityExceeded|HighDecisionFallbackRate|RepeatedEvalFailure|ScrapeError|TargetNotFound|AlreadyBound|RolePaused|Degraded`)
- **Acceptance criteria**:
  - Passes `prometheus.NewPedanticRegistry()` lint checks (valid HELP, TYPE, metric names, consistent label sets).
  - Existing 12 `gpustack_forger_*` counters/histograms remain registered and unchanged.
  - After simulated restart with an empty poller cache, `gpustack_forger_cumulative_tokens` still reports the exact etcd `status.usage` total on the very first scrape.

#### Feature 3: Enriched `v1.ModelDeploymentForgerMetrics` Subresource
Extend [`api/worker/v1/model_deployment_forger.metrics.go`](../api/worker/v1/model_deployment_forger.metrics.go) and [`pkg/worker/extensionapis/worker/model_deployment_forger.metrics.go`](../pkg/worker/extensionapis/worker/model_deployment_forger.metrics.go) additively and regenerate protobuf/deepcopy/OpenAPI via `make generate`:
- **Top-level additions**: `mode`, `suspend`, `conditions[]` (sourced from [`ModelDeploymentForger`](../api/worker/v1alpha1/model_deployment_forger.go)).
- **Per-role additions**: `sloSpec`, `sloState`, `observedBottlenecks[]`, `activeKernelArtifact`, `previousKernelArtifact`, `kernelDispatchByFormat[]`, `canaryProgress` (`{ active, windowSeconds, elapsedSeconds, sampleCount, verdict, artifactName }`), `attention[]` (`{ severity, code, message, observedAt }`, max 16), `historySource` (`"ring_buffer"` or empty), and `history[]` (ordered oldest-to-newest snapshot from the role's `datax.RingBuffer`, max 256).
- **`liveSandbox` additions** (aligned to `forgevo :9095/metrics?format=json`): `target` (`{ engine, engineVersion, manufacturer, gpuArch, modelName, role }`), `dslTier`, `coldStart`, `kbPacks[]`, `slo` (`{ metric, scope, sloFingerprint, amdahlFeasible, optimizableShareRatio }`), `targetKernels[]` (max 32), and `recentEvents[]` (max 20, bounded/redacted).
- **Caching optimization**: Reuse the poller's fresh `datax.Snapshot` entry when younger than the scrape freshness threshold (or fall back to direct bounded scrape if poller snapshot is missing) while always reading latest CRD status from `APIReader`.
- **Acceptance criteria**:
  - All existing `model_deployment_forger_metrics_test.go` tests continue to pass without breaking wire format.
  - Golden JSON fixture tests validate decoding of enriched `forgevo :9095` payloads including unknown-field tolerance and strict bounds (`<= 32` targetKernels, `<= 20` recentEvents, `<= 256` history samples).

#### Feature 4: Shared Grafana Dashboard & Opt-In Standalone Test Monitoring Stack
- **Shared Grafana Dashboard JSON**: Add a Forger Live Observability dashboard JSON under `deploy/gpustack-operator/chart/files/dashboards/` (or repo-standard chart `files/` path) designed for `Grafana 12.2.4` and [`gpustack`](https://github.com/gpustack/gpustack)'s file-provisioning contract (`type: file`, `/etc/dashboards`, `foldersFromFilesStructure: true`, default Prometheus datasource `uid: prometheus`):
  - Variables: `$namespace`, `$forger`, `$target`, `$role`.
  - Panels: Active Forgers overview table, Needs-Attention Alerts table, Outer & Inner Generation progress, Live & Cumulative Token Spend (`short` SI unit → `K`/`M`/`B`/`T`), Token Budget % & Burn Rate, Estimated Cost (USD), Phase Duration Breakdown (`wall`/`llm`/`eval`/`decision`), Per-`op_family` Best Speedup & GPU Time Share, SLO Target vs Observed (`goodput_rps`, `gen_tps`, `ttft_ms`, `itl_ms`, `error_rate`), and Serving Dispatch Format Hits & Fallbacks.
- **Opt-In Standalone Monitoring Stack (Default OFF)**:
  - Add an explicitly disabled-by-default Helm value block (e.g. `observability.standaloneMonitoring.enabled: false`) or standalone dev/test deploy profile deploying `prom/prometheus:v3.5.1` (scraping `gpustack-operator-worker` via existing `prometheus.io/*` annotations) and `grafana/grafana:12.2.4` (provisioning datasource `uid: prometheus` and mounting `/etc/dashboards`).
  - Update `values.yaml`, `values.schema.json`, and `README.md` via chart generation/lint targets.
- **Acceptance criteria**:
  - Default `helm template` renders zero Prometheus or Grafana Deployments, Services, or ConfigMaps.
  - Opt-in `helm template --set ...enabled=true` renders valid manifests pinned to `prom/prometheus:v3.5.1` and `grafana/grafana:12.2.4`, mounting the Forger dashboard under `/etc/dashboards`.
  - `make lint chart` and `make lint docs` pass with zero errors.

### Notes / Constraints / Caveats
- **Go conventions**: Use `snake_case` filenames, accept interfaces and return concrete types, handle errors explicitly (no panics for control flow), keep comments plain and short with zero emoji or spec task IDs.
- **API compatibility**: Keep `v1.ModelDeploymentForgerMetrics` changes strictly additive; run `make generate` after editing `api/worker/v1/*.go`.
- **Passive Prometheus architecture**: `gpustack-operator` only exposes `/metrics` for Prometheus to scrape; it never accepts a Prometheus URL or initiates outbound Prometheus queries.
- **Multi-vendor neutrality**: Keep metric names, labels, dashboard titles, and docs vendor-neutral across all accelerator families.

### Boundaries
- **Always:**
  - Reuse `pkg/utils/datax.{Snapshot,RingBuffer}` for lock-free snapshot publication and bounded local history retention.
  - Keep `ForgeSandbox` `:9095` NetworkPolicy restricted solely to `gpustack-system`.
  - Keep `Collect()` 100% free of network I/O and protected by `prometheus.NewPedanticRegistry()` unit tests.
  - Keep standalone Prometheus/Grafana installation disabled by default.
  - Run `make generate`, `make lint`, `make lint chart`, `make lint docs`, and `go test -race` on all modified packages.
- **Ask first:**
  - Any breaking rename or removal of existing `v1.ModelDeploymentForgerMetrics` fields or `gpustack_forger_*` metric names.
  - Enabling Prometheus/Grafana by default in `deploy/gpustack-operator/chart/values.yaml`.
  - Adding new third-party Go module dependencies.
- **Never:**
  - Scrape `ForgeSandbox` Pods synchronously inside Prometheus `Collect()`.
  - Add outbound Prometheus client or user-controlled URL fetching inside `gpustack-operator`.
  - Export `pod_name`, full `localKernelKey`, `artifact_name`, or arbitrary error strings as Prometheus labels.
  - Commit secrets or relax RBAC beyond read-only pod/forger observation.

### Risks and Mitigations
- **Cardinality explosion under many `ModelDeploymentForger` CRs** → Restrict labels to `{namespace,forger,target,role}` plus closed enums (`op_family`, `phase`, `metric`, `code`, `artifact_format`); keep per-`localKernelKey` and event details strictly in the JSON subresource.
- **Slow sandbox `:9095` scrapes delaying poller rounds** → Bound worker pool concurrency (`8`), enforce `1.5s` HTTP timeout, disable redirects, and cap response size at `1 MiB`.
- **Memory leak from deleted `ModelDeploymentForger` `RingBuffer` entries** → Prune `RingBuffer` map keys against active informer objects on every poll cycle.
- **Counter drop on operator restart** → Compute `gpustack_forger_cumulative_tokens` from etcd-persisted `ModelDeploymentForger.status.usage` plus active sandbox live tokens rather than volatile process-local counters.
- **Chart schema / README drift** → Regenerate and verify with `make lint chart`.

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
- [`api/worker/v1/model_deployment_forger.metrics.go`](../api/worker/v1/model_deployment_forger.metrics.go) — Additive subresource types (`mode`, `suspend`, `conditions`, `sloSpec`, `sloState`, `observedBottlenecks`, `kernelDispatchByFormat`, `canaryProgress`, `attention`, enriched `liveSandbox`, `history[]`, `historySource`) plus generated deepcopy/proto/OpenAPI.
- `pkg/worker/controllers/worker/model_deployment_forger_poller.go` *(new)* — Bounded async sandbox poller using [`pkg/utils/datax/snapshot.go`](../pkg/utils/datax/snapshot.go) and [`pkg/utils/datax/ring.go`](../pkg/utils/datax/ring.go).
- `pkg/worker/controllers/worker/model_deployment_forger_collector.go` *(new)* — Low-cardinality `prometheus.Collector` emitting `gpustack_forger_*` metrics from informer cache + `datax.Snapshot`.
- [`pkg/worker/controllers/worker/model_deployment_forger_metrics.go`](../pkg/worker/controllers/worker/model_deployment_forger_metrics.go) — Keep existing 12 counters/histograms and register the new live collector.
- [`pkg/worker/extensionapis/worker/model_deployment_forger.metrics.go`](../pkg/worker/extensionapis/worker/model_deployment_forger.metrics.go) — Assemble enriched `v1.ModelDeploymentForgerMetrics` from CRD status, poller snapshot / live scrape, and `datax.RingBuffer` history.
- `deploy/gpustack-operator/chart/files/dashboards/forger-live-observability.json` *(new)* — Shared Grafana 12.2.4 dashboard JSON (`uid: prometheus`, `/etc/dashboards`).
- `deploy/gpustack-operator/chart/templates/` & `values.yaml` / `values.schema.json` — Opt-in standalone `Prometheus 3.5.1` + `Grafana 12.2.4` test manifests (default OFF).
- `docs/modules/model-deployment/forger.md` & `docs/reference/model-deployment-forger-internals.md` — Update observability and Prometheus metric documentation.

### Code Style
Follow `gpustack-operator` Go conventions (`snake_case` filenames, `pkg/utils/datax` lock-free primitives, explicit error handling, no reserved Prometheus labels) as in [`pkg/devicemanager/exporter/collector.go`](../pkg/devicemanager/exporter/collector.go) and [`pkg/utils/datax/ring.go`](../pkg/utils/datax/ring.go):

```go
type ForgerHistorySample struct {
	Timestamp        time.Time
	Phase            string
	RunnerPhase      string
	OuterGeneration  int64
	InnerGeneration  int64
	TotalTokens      int64
	CumulativeTokens int64
	BestSpeedup      float64
	SLOMet           bool
	AttentionCount   int
}

type forgerHistoryKey struct {
	Namespace string
	Forger    string
	Role      string
}
```

### Implementation Plan
> TODO — completed by `my-plan`.

### Test Plan
> TODO — completed by `my-plan`.

## Alternatives
1. **Query Prometheus from inside `gpustack-operator` (`--prometheus-url` on the operator)**: Rejected. Adding an outbound Prometheus HTTP client introduces SSRF and credential-management complexity inside the cluster control plane and departs from the passive Kubernetes Prometheus scrape model. Clients (`forgevo status`/`watch`) query Prometheus directly instead.
2. **Use `github.com/nalgeon/unsure` probabilistic sketches (`bloom`/`hll`/`topk`/`tdigest`) for core per-forger state**: Rejected. Active GPU sandboxes are bounded by physical accelerators and Kueue admission, and operators require exact generations, budgets, and attention alerts. Fixed-capacity `datax.RingBuffer` plus low-cardinality Prometheus labels bound memory and TSDB growth deterministically with zero external dependency.
3. **Synchronous HTTP fan-out inside Prometheus `Collect()`**: Rejected. One slow or wedged sandbox Pod would stall `/metrics` scrapes across the entire worker control plane.
4. **Install Prometheus and Grafana by default in `gpustack-operator` Helm chart**: Rejected. Production `gpustack` clusters already provide their own Prometheus and Grafana stack; installing duplicates creates port, resource, and lifecycle conflicts.

## Open Questions
- None.
