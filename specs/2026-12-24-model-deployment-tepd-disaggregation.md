# Spec: ModelDeployment TEPD Disaggregation and Disaggregated Tokenization

Status: Shipped
Type: Feature

## Summary

Add a CPU-only `Tokenize` role kind to `ModelDeployment` to enable tokenize-encode-prefill-decode (TEPD) disaggregation as well as disaggregated tokenization for `Prefill`/`Decode` (TPD) and `Server` (TS) deployments.
A `Tokenize` role runs vLLM's GPU-less `vllm launch render` server (or a user-supplied `command`) in dedicated CPU Pods that scale independently of accelerator-backed roles.
When paired with `llm-d-router`, the operator points `token-producer` (`backend: vllm`) at the `Tokenize` role Service, enables precise KV-cache-aware routing (`precise-prefix-cache-producer`) on single-Pod DP TEPD deployments, and enables tokenize-once prompt forwarding (`forward-prompt-token-ids` in EPP and `--forward-prompt-token-ids` on the decode sidecar) for text prompts while keeping multimodal routing intact.
Deployments without a `Tokenize` role keep identical rendered Pods and router configurations.

## Motivation

### Goals

1. Let platform administrators declare a CPU-only `Tokenize` role alongside `Encode`/`Prefill`/`Decode` (TEPD), `Prefill`/`Decode` (TPD), or `Server` (TS) inside one `ModelDeployment`, scaling tokenization horizontally without consuming accelerators.
2. Offload router-side `/v1/*/render` preprocessing from GPU `Prefill`/`Server` Pods to the `Tokenize` Service under `llm-d-router`.
3. Unlock `precise-prefix-cache-producer` KV-cache-aware routing on single-Pod DP TEPD deployments by using `llm-d-router` `v1.1.0`'s native multimodal feature extraction (`token_ids`, `mm_hashes`, `mm_placeholders`) from `/v1/*/render`.
4. Eliminate redundant text-prompt tokenization on GPU workers under `llm-d-router` + `vLLM` by enabling `forward-prompt-token-ids` in EPP and `--forward-prompt-token-ids` on the decode routing sidecar.
5. Keep admission minimal and safe: require `spec.router`, enforce CPU-only single-Pod invariants and same `(major, minor, patch)` engine-version alignment on managed `Tokenize`, and refuse unrenderable managed `SGLang` `Tokenize` without imposing router-name allowlists or hardware platform matrices.
6. Ensure Services, reciprocal `Tokenize <-> Router` placement preferences, status reporting, health probes, metrics, graceful retirement, `ModelArtifact` metadata-only delivery, and `ModelDeploymentScaler` coexistence handle `Tokenize` cleanly without exposing it as an answering endpoint or KV-cache producer.
7. Validate end-to-end TEPD and TPD behavior on real cluster hardware and publish documentation and benchmark evidence.

Target users:

- Platform administrators operating high-concurrency long-context or multimodal `ModelDeployment` workloads.
- Operators on call who inspect role readiness, metrics, and drain behavior across disaggregated stages.
- Platform developers who maintain `ModelDeployment` controllers, routers, and end-to-end test suites.

Success criteria:

- On a live `vLLM` + `llm-d-router` TEPD cluster (`1R1T1E1P1D`), both text-only and image-bearing chat requests return correct `200 OK` answers through `status.endpoint`.
- Evidence from `Tokenize` Pod logs/metrics and EPP/sidecar telemetry proves that requests hit the `Tokenize` Service, text prompts forward `prompt_token_ids` to GPU workers, multimodal prompts traverse `Tokenize` -> `Encode` -> `Prefill` -> `Decode`, and `KVEventsPublishing=True` (`Publishing`) holds on single-Pod DP TEPD.
- On a `vLLM` + `llm-d-router` TPD (`1R1T1P1D`) and TS (`1R1T1S`) deployment, requests route through the `Tokenize` Service and GPU `Prefill`/`Server` Pods do not require `--enable-scale-out`.
- All 43 existing golden YAML render fixtures and all `testdata/legacy-render` fixtures for `Server`, `PD`, and `EPD` deployments without `Tokenize` remain byte-identical, with `modelDeploymentRenderVersion == 10`.
- `make lint`, `make lint docs`, unit tests, and new end-to-end cases pass.

### Non-Goals

- Skipping `Encode` calls when a multimodal image is fully covered by a warm KV cache prefix.
  Cloudflare's custom Rust load balancer implements this optimization ([Cloudflare TEPD blog](https://blog.cloudflare.com/tepd-disaggregation/), December 23, 2026), whereas `llm-d-router` `v1.1.0` invokes `Encode` on every multimodal request.
- Forwarding `prompt_token_ids` on multimodal prompts.
  `llm-d-router` `v1.1.0`'s `forward-prompt-token-ids` plugin skips requests where `MultiModalFeatures != nil` because upstream vLLM requires processed multimodal features alongside forwarded IDs ([vllm#64721](https://github.com/vllm-project/vllm/issues/64721)).
- Custom router patches in `pack/llm-router/` to add external tokenizer URLs to `vllm-router`, `sgl-router`, or `sglang-gateway`.
  Upstream `vllm-router` tracks shared rendering in [router#653](https://github.com/vllm-project/router/issues/653), and `sgl-router` embeds a local Rust tokenizer.
- A managed standalone tokenizer command for `SGLang`, or wiring `llm-d-router` `token-producer` URL under `SGLang`.
  Upstream SGLang does not ship a standalone `launch render` server yet; users who declare `Tokenize` under `SGLang` must provide `roles[].command`, and `llm-d-router` + `SGLang` stays on approximate prefix tracking.
- Converting existing `Server`, `PD`, or `EPD` deployments to TEPD in place.
  Role kinds and role name sets remain immutable after creation; users create a new `ModelDeployment`.
- Autoscaling (`ModelDeploymentScaler`) priors or dedicated scaling formulas for the `Tokenize` role.
  CPU horizontal scaling is manual (`roles[].replicas`) or external, and `ModelDeploymentScaler` excludes `Tokenize` while continuing to autoscale GPU roles.
- `Tokenize` multi-Pod replicas (`size > 1`), accelerator scheduling, or Kueue joint admission for `Tokenize`.

## Proposal

A user declares a CPU-only `Tokenize` role in `ModelDeployment` alongside `Server`, `Prefill`/`Decode`, or `Encode`/`Prefill`/`Decode` and a `spec.router`.
For `vLLM`, the operator runs `vllm launch render` in the `Tokenize` Pods and fronts them with a per-role Service (`<deployment>-<role>`).
For `llm-d-router`, the operator wires `token-producer` (`backend: vllm`) to that Service, activates `precise-prefix-cache-producer` (including single-Pod DP TEPD), and activates `forward-prompt-token-ids` alongside the decode sidecar's `--forward-prompt-token-ids`.

```yaml
apiVersion: worker.gpustack.ai/v1
kind: ModelDeployment
metadata:
  name: qwen-vl-tepd
  namespace: team-a
spec:
  model:
    name: Qwen/Qwen3-VL-8B-Instruct
  engine:
    name: vLLM
    image: gpustack/runner:cuda13.0-vllm0.34.0
  router:
    name: llm-d-router
  roles:
    - name: tokenize
      kind: Tokenize
      replicas: 2
      # Optional: override with a custom CPU image; non-runner images require explicit engineVersion
      # matching the serving roles' (major, minor, patch) release line.
      # image: vllm/vllm-openai-cpu:v0.34.0
      # engineVersion: "0.34.0"
      resources:
        cpu: "4"
        ram: 8Gi
    - name: encode
      kind: Encode
      replicas: 1
      acceleratorType: gpustack--nvidia-h100-80gb-hbm3-linux-amd64
      resources:
        accelerator: "1"
    - name: prefill
      kind: Prefill
      replicas: 1
      acceleratorType: gpustack--nvidia-h100-80gb-hbm3-linux-amd64
      resources:
        accelerator: "1"
    - name: decode
      kind: Decode
      replicas: 1
      acceleratorType: gpustack--nvidia-h100-80gb-hbm3-linux-amd64
      resources:
        accelerator: "1"
```

Request flow under `llm-d-router` `v1.1.0` + `vLLM` TEPD:

```text
Client -> Envoy -> EPP (llm-d-router)
  1. EPP token-producer (backend: vllm) -> Tokenize Service (vllm launch render /v1/*/render)
     <- returns token_ids + features (mm_hashes, mm_placeholders)
  2. EPP precise-prefix-cache-producer scores Prefill Pods using exact token_ids + mm_hashes
  3a. Text-only (MultiModalFeatures == nil):
      EPP forward-prompt-token-ids writes kv_transfer_params.prompt_token_ids (skips Encode)
      -> Decode Sidecar (--forward-prompt-token-ids) -> Prefill (skips re-tokenization) -> Decode
  3b. Multimodal (MultiModalFeatures != nil):
      EPP forward-prompt-token-ids skips injection (keeps original messages/media)
      -> Decode Sidecar (--ec-connector) -> Encode -> Prefill (EC transfer) -> Decode
```

### User Stories

#### Story 1
As a platform administrator, I want to declare a CPU-only `Tokenize` role in `ModelDeployment` alongside `Encode`/`Prefill`/`Decode`, `Prefill`/`Decode`, or `Server`, so that tokenization scales independently on CPU nodes without competing for GPU resources or blocking GPU inference Pods.

#### Story 2
As a platform administrator, I want the operator to wire `llm-d-router`'s `token-producer` to the `Tokenize` Service, enable precise KV-cache-aware routing on TEPD, and forward rendered prompt token IDs to downstream workers, so that multimodal EPD gains precise prefix routing and GPU workers skip redundant text tokenization.

#### Story 3
As a platform administrator, I want admission to enforce core structural invariants on `Tokenize` (router required, CPU-only, single-Pod replica, engine-version parity, valid sibling roles) without unnecessarily blocking non-`llm-d-router` routers or hardware platforms, so that invalid resource shapes are rejected early while router and engine evolution stays open.

#### Story 4
As an operator on call or platform developer, I want status summaries, health probes, metrics, retirement, scaler coexistence, E2E cases, and benchmarks to cover the `Tokenize` role cleanly, so that I can verify disaggregated tokenization works and diagnose whether tokenization is a bottleneck.

### Core Features & Acceptance Criteria

**F1. API and code generation.**
Add `ModelDeploymentRoleKindTokenize = "Tokenize"` to `ModelDeploymentRoleKind` and both spec and status role-kind enum markers in [api/worker/v1alpha1/model_deployment.go](../api/worker/v1alpha1/model_deployment.go) (`api/worker/v1` aliases `v1alpha1` types).
Acceptance:

- A manifest with `kind: Tokenize` passes OpenAPI schema validation, and `status.roles[].kind` echoes `Tokenize`.
- `kind: Tokenize` is immutable after creation, matching `Server`, `Prefill`, `Decode`, and `Encode`.
- `status.roleSummary` represents `Tokenize` with `T`, ordered before `S`, `E`, `P`, and `D` (for example `1R1T1E1P1D`, `1R1T1P1D`, `1R1T1S`).
- `make generate` runs in the main checkout and updates CRDs, OpenAPI, and protobuf files with no hand-edited generated files.

**F2. Admission rules.**
Enforce structural, resource, and version-parity invariants on `Tokenize` on both create and update, without adding a router-name allowlist or a hardware platform matrix for `Tokenize`.
Acceptance:

- At most one `Tokenize` role is allowed per `ModelDeployment`.
- `Tokenize` requires `spec.router`; omitting `spec.router` is refused.
- `Tokenize` cannot stand alone: it requires either at least one `Server` role, or both `Prefill` and `Decode` (optionally with `Encode`).
  `Tokenize` is excluded from the `hasServer && hasOther` exclusivity check so `TS` is admitted while `Server` + `Prefill`/`Decode`/`Encode` stays refused.
- Admission does **not** reject a deployment solely because `spec.router.name` is not `llm-d-router`.
- Managed `SGLang` `Tokenize` (`command` empty) is refused at admission with an actionable message stating that `SGLang` has no managed render command and requires `roles[].command`; `SGLang` `Tokenize` with `roles[].command` is admitted.
- `Tokenize` must be CPU-only: setting `acceleratorType` or a positive `resources.accelerator` on a `Tokenize` role is refused.
- `Tokenize` must have `size == 1` (reporting errors on the JSON path `size`) and refuses Elastic EP (both on `Tokenize` and mixing `Tokenize` with an Elastic EP `Server`), External/Hybrid DP, `resources.interface` (RDMA/EFA), and `roles[].pause: true`.
- `Tokenize` allows `roles[].command` (take-over mode) even inside an EPD/TEPD deployment; `Encode`, `Prefill`, and `Decode` keep their existing command rules in EPD/TEPD.
- Managed `Tokenize` keeps standard `validateModelDeploymentEngineVersions` enforcement (runner tags auto-parse; non-runner CPU image overrides require explicit `roles[].engineVersion`).
  In addition, admission enforces that a managed `Tokenize` role's effective `engineVersion` shares the same `(major, minor, patch)` release line as every managed `Encode`, `Prefill`, `Decode`, and `Server` role in the same deployment (allowing pre-release suffixes such as `0.30.0` with `0.30.0rc1`, while refusing `0.30.0` with `0.34.0`); take-over `command` roles are skipped.
- When `Encode` is present alongside `Tokenize`, `modelDeploymentEPDPlatform` ignores the CPU-only `Tokenize` role (including its `missingPaths` count).
- `Tokenize` is excluded from `Prefill`/`Decode` parallelism checks, accelerator-sharing checks, `spec.kvCache` pool transport and dtype checks, and the `ModelDeploymentScaler` replica-edit fence (`modelDeploymentScalerReplicaCountsChanged`).
- Because single-Pod DP TEPD behind `llm-d-router` enables KV events, existing `validateModelDeploymentLLMDRouterKVEventsModelName` (`@` refusal) applies automatically.

**F3. Role plumbing, Pod rendering, artifact delivery, and placement.**
Render `Tokenize` Pods as stateless CPU preprocessing servers without KV transfer, KV cache store, KV events, encoder-cache connectors, or engine-sentinel.
Acceptance:

- `ModelDeploymentRoleUpstreamKind(ModelDeploymentRoleKindTokenize)` returns `"tokenize", true`, stamped onto `modeldeployment.gpustack.ai/role-kind=tokenize`, and round-trips through `modelDeploymentRoleKindFromUpstream`.
- Keep `Tokenize` out of `pkg/worker/kvcache/inject` entirely: the controller skips connector synthesis for `Tokenize`, and the exhaustive guard test in [model_deployment_role_kind_guard_test.go](../pkg/worker/controllers/worker/model_deployment_role_kind_guard_test.go) carries an explicit `Tokenize` row.
- Every role-kind switch in `pkg/worker/` handles `Tokenize` explicitly and never defaults it to `Server`.
- For managed `vLLM` `Tokenize` roles (`command` empty), the operator renders `vllm launch render <model> --host 0.0.0.0 --port <port> --served-model-name <spec.model.name>` plus defaulted compile/HF cache environment variables and user `extraArgs`/`env`.
- Managed `Tokenize` roles omit `--kv-transfer-config`, `--kv-events-config`, `--ec-transfer-config`, Mooncake volumes/env, decode routing sidecars, `--load-format model-transfer`, and `engine-sentinel` injection.
- When `spec.model.artifactRef` is set:
  - `Engine` delivery passes repository and `--revision` with the download cache volume (`vllm launch render` loads config/tokenizer files without model weights).
  - `PVC` and `Image` deliveries mount the model read-only at `/var/lib/gpustack/model` and pass that path.
  - `Remote` (both `Require` and `Prefer`) and `Node` deliveries special-case `Tokenize` *before* `modelTransferForRole`: they render a read-only metadata-only CSI volume at `/var/lib/gpustack/model` carrying `model-transfer.gpustack.ai/delivery=metadata` and the deployment's public discovery ConfigMap (`model-transfer.gpustack.ai/client-config`, reconciled for `Node` + `Tokenize` as well as `Remote`) so air-gapped CPU nodes fetch only config/tokenizer files from in-cluster `model-transfer` sources via kubelet's CSI token—with no broker token volume, no staged wheel, no `--load-format model-transfer`, and no `RoleSourceReady`, `LiveRemoteOrdinals`, or GPU cache `placementPreference` attachment—so `Require` never blocks the deployment and `Prefer`/`Node` never pull full weights onto CPU nodes.
- When `roles[].command` is set on `Tokenize`, take-over rendering applies as on other roles (`status.roles[].unmanaged: true`), while the per-role Service still fronts the Pods.
- `Tokenize` Pods are scheduled directly by `kube-scheduler` without Kueue pod groups or GPU queue labels (reusing existing `role.AcceleratorType == ""` handling); accelerated sibling roles retain atomic Kueue joint admission.
- `Tokenize` Pods render a soft node-level Pod affinity (`preferredDuringSchedulingIgnoredDuringExecution` on `kubernetes.io/hostname`, `weight: 50`) matching the same deployment's managed router Pod labels (`app.kubernetes.io/name: model-deployment`, `app.kubernetes.io/instance: <md>`, `modeldeployment.gpustack.ai/router: <router>`), and the Router Deployment renders the reciprocal soft affinity (`Router -> Tokenize`, `weight: 50`) only when `Tokenize` is declared so first-rollout scheduling converges cleanly.
  `Prefill`, `Decode`, `Encode`, and `Server` Pods do not add affinity toward `Tokenize`, and EPD co-location weights (`Prefill <-> Decode: 100`, `Encode <-> Prefill: 50`) stay unchanged.
- `Tokenize` Pods get startup, readiness, and liveness HTTP probes on `/health` (unless take-over `command` or client-cert TLS disables probes).

**F4. Router integration (`llm-d-router` and selector hygiene on all routers).**
Wire `llm-d-router` to `Tokenize` and keep `Tokenize` out of answering worker sets and eligibility/discovery state across every router.
Acceptance:

- `modelDeploymentTokenizerRole(md)` selects `Tokenize` first (before `Prefill`, then `Server`), so `router.Input.TokenizerEndpoint` points to `http://<md>-<tokenize-role>.<ns>.svc:<port>` (or `https://` when TLS is configured on `Tokenize`).
- In `renderModelDeploymentRouterObjectsWithProxy`:
  - `Tokenize` is filtered out of `router.Input.Roles` *after* all `md.Spec.Roles`-indexed loops so role index alignment is preserved and `status.router.roles[]` omits `Tokenize`.
  - `Tokenize` (managed or take-over) is excluded from `controllable`/`unjudgeable`, `endpointActivatable`/`everyActivatable`, `stageFiltered`, `hasUnmanagedRoles`, `router-candidate` stamping, and the answering-role shared serving `ports` check (so `Tokenize` can use its own port without failing router render).
- On `llm-d-router`:
  - `endpointSelectorTerms` appends `modeldeployment.gpustack.ai/role-kind!=tokenize` only when `Tokenize` is declared; `epp.yaml` renders no `tokenize` filter or scheduling profile.
  - When `Tokenize` is declared on a single-Pod DP `vLLM` TEPD deployment, `modelDeploymentLLMDRouterDisablesKVEvents` returns `false`: `Prefill` publishes KV events, `KVEventsPublishing` reports `True` (`Publishing`), and `epp.yaml` renders `token-producer` (`vllm.url` = `Tokenize` Service) paired with `precise-prefix-cache-producer` and `prefixMatchInfoProducerName: precise-prefix-cache-producer` on `prefix-based-pd-decider`.
  - Existing EPD deployments **without** `Tokenize` keep their current `approx-prefix-cache-producer` + bare `token-producer` rendering unchanged.
  - Whenever `Tokenize` + `vLLM` + `llm-d-router` is active (TEPD, TPD, or TS, on both single-Pod DP with `precise-prefix-cache-producer` and multi-Pod DP with `approx-prefix-cache-producer`), `epp.yaml` wires `token-producer` to `Tokenize` and includes `forward-prompt-token-ids` (`trustCallerTokenIDs: false`), and on disaggregated PD/TEPD shapes the decode routing sidecar appends `--forward-prompt-token-ids`.
- On `vllm-router`, `sgl-router`, and `sglang-gateway`:
  - When `Tokenize` is declared on an undivided `TS` shape, `EndpointLabels` includes `modeldeployment.gpustack.ai/role-kind=server` for `vllm-router` and `sglang-gateway` (added only when `Tokenize` is present so existing argv renders stay byte-identical), and `sgl-router`'s undivided role-kind selector skips both `encode` and `tokenize`.
  - `Tokenize` Pods are excluded from `--prefill-selector`, `--decode-selector`, `EndpointSlice` discovery labels, and `--epd-config`, even when `Tokenize` is listed first in `spec.roles`.
- The deployment-wide `<md>` Service and `status.endpoint` never target `Tokenize`, regardless of role ordering in `spec.roles`.

**F5. Services, status, metrics, retirement, and scaler coexistence.**
Acceptance:

- `Tokenize` gets a `<deployment>-<role>` Service fronting its Pods on the role's HTTP port.
- `RoleKindsReady` and `status.roles[]` include `Tokenize`; `modelDeploymentKVEventsConfig` and `observeModelDeploymentKVEvents` exclude `Tokenize`.
- `GroupForward` probe treats `Tokenize` as `NotApplicable`.
- The `ModelDeployment` `/metrics` subresource does not mark a healthy `Tokenize` Pod as partial for missing inference gauges (`num_requests_running`, `num_requests_waiting`, KV cache utilization), while a failed scrape of a `Tokenize` Pod still marks the snapshot partial (reconciled with T0 PoC verification of `/metrics` on `vllm launch render`).
- Retirement of a `Tokenize` replica never reads a missing in-flight gauge as idle; it follows the bounded withdrawal + drain + settle window used by `Encode` before deleting the Pod.
  PreStop drain on `Tokenize` degenerates safely to bounded settle (no inference gauge dependency).
- `ModelDeploymentScaler` excludes `Tokenize` from catalog prior resolution, planner, sampler (`MetricsReady` / `HoldScaleDown`), constraints, and actuation, and `ModelDeploymentForger` excludes `Tokenize` from SLO checks; users continue scaling `Tokenize` replicas manually.

**F6. Proof of concept, end-to-end tests, benchmark, and documentation.**
Acceptance:

- Live cluster PoC (`T0`) runs `vLLM` + `llm-d-router` on TEPD (`1R1T1E1P1D`) and TPD (`1R1T1P1D`) using real GPUs for serving/encoding roles and CPU nodes (or CPU-only Pods) for `Tokenize`, recording:
  - Successful text-only and multimodal image chat requests via `status.endpoint`.
  - Verification that `vllm launch render` runs cleanly without GPU access (recording whether the standard CUDA `gpustack/runner` image works GPU-less or requires a CPU image via `roles[].image` + `roles[].engineVersion`) and exposes `/metrics` with HTTP 200.
  - Verification that `Tokenize` receives `/v1/chat/completions/render` traffic, `forward-prompt-token-ids` forwards IDs on text prompts, multimodal prompts bypass `prompt_token_ids` injection and traverse `Encode` -> `Prefill` -> `Decode`, `precise-prefix-cache-producer` achieves nonzero multimodal prefix-cache hits on repeated images, and multi-Pod DP URL `token-producer` + `approx-prefix-cache-producer` loads cleanly.
- Non-accelerator unit, golden YAML, and E2E tests cover admission rules, Pod rendering, `Tokenize <-> Router` affinity, metadata-only `ModelArtifact`, `llm-d-router` config and sidecar flags, selector exclusion across all routers (with `Tokenize` first), take-over `Tokenize`, Services, status (`roleSummary`, `RoleKindsReady`, `KVEventsPublishing`), metrics, retirement, scaler coexistence, and unchanged legacy golden fixtures (`43` golden YAML pairs + all `legacy-render` fixtures, `modelDeploymentRenderVersion == 10`).
- Benchmark comparison contrasts `PD` vs `TPD` (long-context text) and `EPD` vs `TEPD` (multimodal) reporting TTFT, TPOT, and throughput under varying concurrency.
- Documentation adds TEPD / disaggregated tokenization coverage under `docs/modules/model-deployment/` and updates `docs/README.md`, `routing.md`, `configuration.md`, `encode-prefill-decode.md`, and `engine-versions.md` (explicitly stating: non-`llm-d-router` idle behavior, `llm-d-router` + `v1.1.0` sidecar image floor, `engineVersion` release-line parity and LoRA/chat-template parity contract, `@` model-name refusal on TEPD, and deleting `Tokenize` deployments before operator downgrade). `make lint docs` passes.

### Notes / Constraints / Caveats

- **Upstream evidence (verified at spec/plan time):**
  - `vllm launch render` exists in upstream vLLM from `v0.19.0` onward (`vllm/entrypoints/cli/launch.py`, `vllm/entrypoints/launchers/render/entry.py`, `vllm/entrypoints/launchers/api_server/routers.py`; [CLI docs](https://docs.vllm.ai/en/latest/cli/launch/render/), [Renderer APIs](https://docs.vllm.ai/en/latest/serving/online_serving/renderer/)). It clears `model_config.quantization`, sets `VLLM_CPU_KVCACHE_SPACE = 0`, skips model weight loading, calls `register_instrumentator_api_routers(app)` (serving `/health`, `/version`, `/metrics`), and serves `/v1/chat/completions/render`, `/v1/completions/render`, `/v1/messages/render`, `/v1/responses/render`, `/derender`, and `/v1/models`.
  - `llm-d-router` `v1.1.0` is bundled in the decode sidecar (`gpustack/mirrored-llm-d-router-disagg-sidecar:v1.1.0`) and in `pack/llm-router/Dockerfile`; however, published `gpustack/llm-router:v0.6.4` predates adding `"forward-prompt-token-ids"` to `observer.SupportedPlugins` in [0001-observer-endpoints-and-dispatch.patch](../pack/llm-router/patches/llm-d/0001-observer-endpoints-and-dispatch.patch), so default [settings](../pkg/worker/settings/value.go) stay on `v0.6.4` until the next `gpustack/llm-router` image build is published.
  - In `llm-d-router` `v1.1.0`, `token-producer` (`backend: vllm` / `vllm.url`) parses both `token_ids` and `features` (`mm_hashes`, `mm_placeholders`) into `MultiModalFeatures` ([tokenizer README](https://github.com/llm-d/llm-d-router/blob/v1.1.0/pkg/epp/framework/plugins/requesthandling/dataproducer/tokenizer/README.md)) and feeds both `precise-prefix-cache-producer` and `approx-prefix-cache-producer`.
  - In `llm-d-router` `v1.1.0`, `forward-prompt-token-ids` is an Alpha `PreRequest` plugin enabled by `--allow-experimental-plugins=true` (already passed by the operator). It forwards `kv_transfer_params.prompt_token_ids` on chat/messages/responses and token arrays on completions (supported by vLLM `>= 0.27.0`), skips multimodal prompts (`MultiModalFeatures != nil`), and strips untrusted caller-supplied IDs when `trustCallerTokenIDs: false` ([forwardtokens README](https://github.com/llm-d/llm-d-router/blob/v1.1.0/pkg/epp/framework/plugins/requesthandling/forwardtokens/README.md)).
  - `vllm-router` (`v0.1.18.1` / `main`) has no external tokenizer/render URL CLI flag ([vllm-project/router#653](https://github.com/vllm-project/router/issues/653) is an open RFC).
  - `sgl-router` (`router-v0.1.0`) embeds a Rust tokenizer (`--tokenizer-path`, `--tokenizer-backend=fast`), and SGLang has no standalone render server yet.
- **Placement rationale (`Tokenize <-> Router` instead of `Tokenize -> Prefill`):**
  `Encode` transfers large multimodal tensors directly to `Prefill`, so co-locating `Encode` with `Prefill` reduces cross-node bandwidth.
  `Tokenize` never communicates directly with `Prefill`; every call occurs on the `Router (EPP) <-> Tokenize` HTTP leg.
  Reciprocal soft affinity (`Tokenize <-> Router`, `weight: 50`, rendered only when `Tokenize` is declared) shortens the `/v1/*/render` round trip even on initial creation (where unqueued CPU `Tokenize` schedules before Router) while keeping both CPU-only Pods in the CPU node pool instead of pulling CPU-heavy tokenization onto GPU `Prefill` nodes.
- **Token parity contract:**
  Because `forward-prompt-token-ids` causes GPU workers to execute the token IDs produced by `Tokenize`, admission enforces matching `(major, minor, patch)` `engineVersion` across managed `Tokenize` and serving/encoding roles, and users must keep model revision, tokenizer, chat template, LoRA, and parser flags (`--chat-template`, `--tokenizer`, `--tokenizer-mode`, `--enable-auto-tool-choice`, `--reasoning-parser`, `--enable-lora`) aligned across roles.
- **No `--enable-scale-out` required on GPU roles:**
  Without `Tokenize`, `vLLM >= 0.30.0` behind `llm-d-router` requires `--enable-scale-out` on `Prefill`/`Server` Pods so `token-producer` can call `/render`. With `Tokenize`, `vllm launch render` exposes `/render` unconditionally, so GPU workers no longer serve `/render`.
- **Non-`llm-d-router` admission behavior:**
  By explicit design decision, admission does not reject `Tokenize` when `spec.router.name` is `vllm-router`, `sgl-router`, or `sglang-gateway`. Until upstream routers add external tokenizer support, `Tokenize` Pods will run idle under those routers (though an unhealthy `Tokenize` Pod still reflects in `RoleKindsReady` and deployment phase); documentation must state this clearly.
- **Router/sidecar image overrides and downgrade:**
  Users pinning custom `spec.router.image` or sidecar settings must keep an `llm-d-router` `v1.1.0` build carrying the `"forward-prompt-token-ids"` observer allowlist patch (`gpustack/llm-router > v0.6.4`) and sidecar `>= v1.1.0` for `forward-prompt-token-ids` and `--forward-prompt-token-ids`.
  Before downgrading the operator to a release predating `Tokenize`, users must delete `ModelDeployment` resources declaring `kind: Tokenize` (an older operator cannot map the unknown role kind).
- **CPU image compatibility:**
  `spec.engine.image` defaults to the deployment's GPU runner image (for example `gpustack/runner:cuda13.0-vllm0.34.0`). `T0` verified that `gpustack/runner:cuda13.0-vllm0.34.0` runs `vllm launch render` cleanly GPU-less on CPU-only nodes with `/health` HTTP 200 and `/metrics` HTTP 200 (0 `vllm:*` inference gauges); `roles[].image` + `roles[].engineVersion` remains available as an explicit CPU image override.
- **Observer plugin allowlist:**
  `llm-d-router` `v1.1.0`'s observer allowlist (`SupportedPlugins` in [0001-observer-endpoints-and-dispatch.patch](../pack/llm-router/patches/llm-d/0001-observer-endpoints-and-dispatch.patch)) initially omitted `"forward-prompt-token-ids"`, causing `observer.SupportedPlugins` to reject TEPD profiles; adding `"forward-prompt-token-ids"` to `SupportedPlugins` restores observer telemetry on `Tokenize` deployments.
- **Comparison with Cloudflare TEPD:**
  Cloudflare's architecture ([blog](https://blog.cloudflare.com/tepd-disaggregation/)) uses `vllm launch render` with `fastokens` on CPU, `vLLM --mm-encoder-only` with Mooncake EC connector, and a custom Rust load balancer with KV Lookup that also skips `Encode` on warm KV prefixes. This spec adopts the standard upstream `vllm launch render` + `llm-d-router` `v1.1.0` stack without maintaining a custom router fork.

### Boundaries

- **Always:**
  - Keep rendered Pods and router configurations of deployments without `Tokenize` byte-identical (`modelDeploymentRenderVersion == 10`), verified by all 43 existing golden YAML fixtures and all `testdata/legacy-render` fixtures.
  - Land API changes in `api/worker/v1alpha1/` first and run `make generate` in the main checkout before dependent controller/webhook changes.
  - Re-run `make generate` after `make lint` if `make lint` edits API files (`make lint` writes via `goimports-reviser` and `golangci-lint --fix`).
  - Write table-driven tests for every new admission rule, role-kind branch, Pod render path, placement affinity, artifact delivery, scaler exclusion, and router render path.
  - Keep `Tokenize` excluded from answering endpoints, deployment-wide `<md>` Service, `status.endpoint`, `status.router.roles[]`, and KV event publisher sets across all routers.
  - Document upstream limits transparently (multimodal `prompt_token_ids` skip, no skip-encode optimization, non-`llm-d-router` idle behavior, `v1.1.0` image requirement, and downgrade guidance).
- **Ask first:**
  - Adding any new CRD fields beyond the `Tokenize` enum value (for example explicit opt-in knobs for `forward-prompt-token-ids` or `minTokens`).
  - Modifying `pack/llm-router/` or bumping default router/sidecar images.
  - Raising engine version floors for deployments that do not declare `Tokenize`.
- **Never:**
  - Block `Tokenize` at admission solely because `spec.router.name != "llm-d-router"`.
  - Schedule `Tokenize` Pods onto GPUs or bind them to Kueue GPU queues.
  - Hand-edit generated CRD, deepcopy, conversion, or protobuf files.
  - Route inference generation traffic directly to `Tokenize` Pods.

### Risks and Mitigations

- Non-`llm-d-router` routers (`vllm-router`, `sgl-router`, `sglang-gateway`) accept `Tokenize` at admission but never send traffic to it → Document the behavior prominently in the routing and TEPD guides, and enforce `role-kind=server` / `tokenize` exclusion in undivided and split selectors (`T4`, `T6`) so generation traffic never hits `Tokenize` Pods.
- Tokenizer, vLLM version, or chat-template mismatch between `Tokenize` and `Prefill`/`Decode`/`Server` causes `forward-prompt-token-ids` to serve unintended token IDs → Enforce same `(major, minor, patch)` `engineVersion` release line at admission (`T3`), share `spec.model.name` and `spec.model.artifactRef`, and document flag parity (`--chat-template`, `--tokenizer*`, `--enable-lora`).
- Standard CUDA/ROCm/CANN `gpustack/runner` images might fail to import CUDA/NPU modules on a CPU-only node when running `vllm launch render` → Validate in `T0` first; document `roles[].image` + `roles[].engineVersion` CPU override if required.
- `Tokenize` Pod failure or overload becomes a single point of failure for `llm-d-router` `token-producer` → Support `replicas > 1` behind `<deployment>-<role>` Service, attach `/health` readiness/liveness probes, refuse `roles[].pause: true` (`T3`), and document production sizing (`replicas >= 2`, explicit CPU/RAM requests).
- Take-over `Tokenize` (`roles[].command`) could accidentally flip GPU roles into marker-backed discovery or zero `pollFailureThreshold` → Exclude `Tokenize` from `controllable`/`unjudgeable`, `everyActivatable`, `hasUnmanagedRoles`, and `router-candidate` stamping (`T2`, `T6`) and cover with unit tests.
- `ModelArtifact` `Remote` (`Require`/`Prefer`) or `Node` delivery could block the whole deployment on CPU-only `Tokenize` or pull full model weights onto CPU nodes → Special-case `Tokenize` before `modelTransferForRole` (`T5`) to mount the read-only metadata-only CSI view without broker/wheel/placement preference; verify `model-manager` availability on CPU nodes and document `Engine`/`PVC` fallback if CPU nodes lack the CSI driver.
- `ModelDeploymentScaler` could refuse catalog priors, stall on `WaitingForMetrics`, or freeze manual `Tokenize` replica edits → Exclude `Tokenize` across scaler priors, planner, sampler, constraints, actuation, and webhook replica fence (`T3`, `T8`).
- `vllm launch render` `/metrics` endpoint could differ on older runner images while `modelDeploymentMemberExecution` keys on `prometheus.io/port` → Verify `/metrics` 200 in `T0`; keep managed-pod classification intact and handle missing inference gauges without marking healthy `Tokenize` Pods partial (`T5`, `T7`).
- Multimodal KV block hashes published by vLLM `Prefill` could disagree with `precise-prefix-cache-producer` computed from `mm_hashes`/`mm_placeholders` → Verify nonzero multimodal prefix-cache hits in `T0` before declaring TEPD verified.
- User-pinned older router/sidecar image (`< v1.1.0`) or `gpustack/llm-router <= v0.6.4` without the `SupportedPlugins` observer patch would reject `forward-prompt-token-ids`, `/observer/endpoints`, or `--forward-prompt-token-ids` → Document the `llm-d-router` `v1.1.0` + observer-patch floor (`gpustack/llm-router > v0.6.4`) and sidecar `>= v1.1.0` (`T11`).
- Operator downgrade while a `Tokenize` deployment exists causes the older controller to fail mapping `kind: Tokenize` → Document deleting `Tokenize` deployments before downgrade (`T11`).
- Role-kind branches elsewhere treat "not Prefill, not Decode, not Encode" as `Server` → Extend `model_deployment_role_kind_guard_test.go` with a `Tokenize` row (`T2`) and audit all `Encode` / non-P/D branches across `pkg/worker/`.

## Design Details

### Commands

**Execution environments:**

- **Local macOS host (`go 1.27.3`, matching `go.mod`):** code generation, linting, unit tests, and golden fixture verification. Always set `GOTOOLCHAIN=local` so Go does not switch toolchains silently.
- **Remote GPU + CPU cluster (`testing/infra` + `kubectl` context):** live PoC (`T0`), GPU E2E (`T10`), and benchmarks (`T11`), using non-preemptible machines per `gpustack-operator-e2e` and `gpustack-operator-benchmark`.

```bash
export GOTOOLCHAIN=local

make generate                                              # after API edits under api/worker/v1alpha1/ (run in main checkout)
make lint                                                  # Go and shell lint (note: modifies imports/fixes; re-run make generate if api/ changed)
make lint docs                                             # Markdown, spec checks, docs/README.md index, and Hugo site build
make lint agents-shell                                     # shell gate for .agents/skills/ changes (T10)
go test ./api/... ./pkg/worker/... -count=1                # unit and golden tests for touched packages
RACE=false make test                                       # full repository unit suite matching CI
```

### Project Structure

- [api/worker/v1alpha1/model_deployment.go](../api/worker/v1alpha1/model_deployment.go): `ModelDeploymentRoleKindTokenize` constant and spec/status OpenAPI enum markers (`api/worker/v1` aliases `v1alpha1`).
- [pkg/worker/webhooks/worker/model_deployment.go](../pkg/worker/webhooks/worker/model_deployment.go), [pkg/worker/webhooks/worker/model_deployment_epd.go](../pkg/worker/webhooks/worker/model_deployment_epd.go), [pkg/worker/webhooks/worker/model_deployment_version.go](../pkg/worker/webhooks/worker/model_deployment_version.go), [pkg/worker/webhooks/worker/model_deployment_elastic.go](../pkg/worker/webhooks/worker/model_deployment_elastic.go), and [pkg/worker/webhooks/worker/model_deployment_scaler.go](../pkg/worker/webhooks/worker/model_deployment_scaler.go): `Tokenize` topology, CPU-only, `size == 1`, `pause`, managed `SGLang`, `(major, minor, patch)` version-line alignment, EPD/KV exemptions, and scaler replica-fence exemption.
- [pkg/worker/controllers/worker/model_deployment.go](../pkg/worker/controllers/worker/model_deployment.go), [pkg/worker/controllers/worker/model_deployment_connector.go](../pkg/worker/controllers/worker/model_deployment_connector.go), [pkg/worker/controllers/worker/model_deployment_connector_epd.go](../pkg/worker/controllers/worker/model_deployment_connector_epd.go), and [pkg/worker/controllers/worker/model_deployment_fabric.go](../pkg/worker/controllers/worker/model_deployment_fabric.go): `Tokenize` role mapping, `vllm launch render` base command, no-KV/no-EC synthesis (staying out of `pkg/worker/kvcache/inject`), and fabric exclusion.
- [pkg/worker/controllers/worker/model_deployment_render.go](../pkg/worker/controllers/worker/model_deployment_render.go), [pkg/worker/controllers/worker/model_deployment_artifact.go](../pkg/worker/controllers/worker/model_deployment_artifact.go), [pkg/worker/controllers/worker/model_deployment_transfer.go](../pkg/worker/controllers/worker/model_deployment_transfer.go), and [pkg/worker/controllers/worker/model_deployment_group_shape.go](../pkg/worker/controllers/worker/model_deployment_group_shape.go): `vllm launch render` Pod rendering, `Tokenize -> Router` soft hostname affinity, decode sidecar `--forward-prompt-token-ids`, probes, engine-sentinel exclusion, and metadata-only `ModelArtifact` CSI delivery.
- [pkg/worker/controllers/worker/model_deployment_router.go](../pkg/worker/controllers/worker/model_deployment_router.go) and [pkg/worker/controllers/worker/model_deployment_parallelism.go](../pkg/worker/controllers/worker/model_deployment_parallelism.go): `TokenizerEndpoint` selection (`Tokenize` first), post-loop `router.Input.Roles` filtering, eligibility/unmanaged exclusion, `endpointSelector` and undivided `EndpointLabels` hygiene, reciprocal `Router -> Tokenize` soft affinity, and `modelDeploymentLLMDRouterDisablesKVEvents` update for TEPD.
- [pkg/worker/controllers/worker/model_deployment_service.go](../pkg/worker/controllers/worker/model_deployment_service.go), [pkg/worker/controllers/worker/model_deployment_status.go](../pkg/worker/controllers/worker/model_deployment_status.go), and [pkg/worker/controllers/worker/model_deployment_kv_events.go](../pkg/worker/controllers/worker/model_deployment_kv_events.go): per-role `<md>-<role>` Service, front-door exclusion, `roleSummary` (`T` first), `RoleKindsReady`, and `KVEventsPublishing` exclusion.
- [pkg/worker/controllers/worker/model_deployment_drain.go](../pkg/worker/controllers/worker/model_deployment_drain.go), [pkg/worker/controllers/worker/model_deployment_drain_collector.go](../pkg/worker/controllers/worker/model_deployment_drain_collector.go), [pkg/worker/controllers/worker/model_deployment_retirement.go](../pkg/worker/controllers/worker/model_deployment_retirement.go), [pkg/worker/controllers/worker/model_deployment_group_forward_probe.go](../pkg/worker/controllers/worker/model_deployment_group_forward_probe.go), [pkg/worker/controllers/worker/model_deployment_health.go](../pkg/worker/controllers/worker/model_deployment_health.go), and [pkg/worker/extensionapis/worker/model_deployment.metrics.go](../pkg/worker/extensionapis/worker/model_deployment.metrics.go): bounded-window retirement, non-applicable forward probe, and metrics partial-scrape exemption.
- [pkg/worker/controllers/worker/model_deployment_scaler_priors.go](../pkg/worker/controllers/worker/model_deployment_scaler_priors.go), [pkg/worker/controllers/worker/model_deployment_scaler_planner.go](../pkg/worker/controllers/worker/model_deployment_scaler_planner.go), [pkg/worker/controllers/worker/model_deployment_scaler_sampler.go](../pkg/worker/controllers/worker/model_deployment_scaler_sampler.go), [pkg/worker/controllers/worker/model_deployment_scaler_constraints.go](../pkg/worker/controllers/worker/model_deployment_scaler_constraints.go), [pkg/worker/controllers/worker/model_deployment_forger_slo.go](../pkg/worker/controllers/worker/model_deployment_forger_slo.go), and [pkg/worker/scaling/algorithm/algorithm.go](../pkg/worker/scaling/algorithm/algorithm.go): scaler and forger exclusion of `Tokenize`.
- [pkg/worker/kvcache/router/router.go](../pkg/worker/kvcache/router/router.go) and [pkg/worker/kvcache/router/argv.go](../pkg/worker/kvcache/router/argv.go): `llm-d-router` `epp.yaml` (`token-producer`, `precise-prefix-cache-producer` on TEPD, `forward-prompt-token-ids`, no `tokenize` profile) and selector exclusion for `vllm-router`, `sgl-router`, and `sglang-gateway`.
- [pkg/worker/controllers/worker/model_deployment_role_kind_guard_test.go](../pkg/worker/controllers/worker/model_deployment_role_kind_guard_test.go), [pkg/worker/controllers/worker/model_deployment_golden_yaml_test.go](../pkg/worker/controllers/worker/model_deployment_golden_yaml_test.go), and [pkg/worker/controllers/worker/model_deployment_legacy_render_test.go](../pkg/worker/controllers/worker/model_deployment_legacy_render_test.go): exhaustive role-kind guard table and frozen golden render suites.
- [docs/modules/model-deployment/encode-prefill-decode.md](../docs/modules/model-deployment/encode-prefill-decode.md), [docs/modules/model-deployment/routing.md](../docs/modules/model-deployment/routing.md), [docs/modules/model-deployment/configuration.md](../docs/modules/model-deployment/configuration.md), and [docs/modules/model-deployment/engine-versions.md](../docs/modules/model-deployment/engine-versions.md): user-facing guides and compatibility tables.

### Code Style

Follow the existing role-kind declaration style in [api/worker/v1alpha1/model_deployment.go](../api/worker/v1alpha1/model_deployment.go):

```go
const (
	// ModelDeploymentRoleKindServer is a role that serves whole requests by itself: prefill and
	// decode in one process. It is the default and the only kind a single-role deployment has, and
	// it is refused alongside any other kind, because "one plain server plus a prefiller" is not a
	// shape anything consumes.
	ModelDeploymentRoleKindServer ModelDeploymentRoleKind = "Server"
	// ModelDeploymentRoleKindPrefill is a role that computes the prompt's KV blocks and hands them
	// on rather than decoding them itself.
	ModelDeploymentRoleKindPrefill ModelDeploymentRoleKind = "Prefill"
	// ModelDeploymentRoleKindDecode is a role that consumes KV blocks a prefiller produced and
	// generates tokens from them.
	ModelDeploymentRoleKindDecode ModelDeploymentRoleKind = "Decode"
	// ModelDeploymentRoleKindEncode is a role that runs the multimodal encoder and hands its
	// output to a prefiller rather than producing tokens itself.
	ModelDeploymentRoleKindEncode ModelDeploymentRoleKind = "Encode"
)
```

Key conventions:

- Use `snake_case` filenames for Go sources and tests.
- Write table-driven tests asserting observable final state; keep golden render fixtures for legacy shapes untouched.
- Reuse helpers under `pkg/utils/` (`json`, `slicex`, `stringx`, etc.) instead of ad-hoc stdlib wrappers.
- Keep comments plain and short, with no emoji, decorative symbols, or spec task IDs.

### Implementation Plan

**Phase 0. De-risk PoC and API foundation (parallel).**

- [x] **T0 · Live PoC: `vllm launch render` + `llm-d-router v1.1.0` TEPD & TPD**
      Blocked by: None
      Owns: None (remote cluster verification; findings feed T5, T6, T10, T11)
      Gate: review
      Acceptance: Runs `vllm launch render` GPU-less on a CPU node (recording whether `gpustack/runner:cuda*-vllm*` works GPU-less or requires a CPU image override and verifying `/health` and `/metrics` HTTP 200); validates `1R1T1E1P1D` and `1R1T1P1D` behind `llm-d-router v1.1.0` covering `token-producer` schema (`vllm.url` / `backend: vllm`), `forward-prompt-token-ids` + sidecar `--forward-prompt-token-ids` on text prompts, multimodal `Tokenize -> Encode -> Prefill -> Decode` without token-ID injection, `precise-prefix-cache-producer` nonzero multimodal prefix-cache hit parity on repeated images, multi-Pod DP URL `token-producer` + `approx-prefix-cache-producer`, `minTokens` latency, and kube-proxy spread across `Tokenize` replicas.
      Verify: Captured request outputs, `Tokenize` `/v1/chat/completions/render` and `/metrics` logs, EPP/sidecar telemetry, and `KVEventsPublishing=True` status recorded in the run report.
      Result: Verified on a managed Kubernetes v1.35.12 cluster (1 CPU-only node with 8 vCPU / 32 GiB RAM + 2 GPU nodes with 2 × NVIDIA L40S 48 GB each, cross-node TCP) running `Qwen/Qwen2.5-VL-7B-Instruct` (`ModelArtifact` + `ModelPrefetch` `Node` delivery on GPU nodes; metadata-only CSI with `client-config` on `Tokenize`). `gpustack/runner:cuda13.0-vllm0.34.0` ran `vllm launch render` cleanly GPU-less (`/health` HTTP 200, `/metrics` HTTP 200, 0 `vllm:*` gauges). Equal 3-GPU `1R2T1E1P1D` (`Tokenize` 2 × `2 vCPU / 8 GiB`) behind `llm-d-router` `v1.1.0` + disaggregation sidecar `v1.1.0` completed all 19 benchmark cells (308/308 requests, 0 errors): `Tokenize` replicas served `219 + 145 = 364` `/v1/chat/completions/render` calls and `0` completions; `Encode` served `280`, `Prefill` `362`, `Decode` `362`; sidecar logged `280` `encode-prefill-decode` and `84` `prefill-decode` paths; EPP metrics recorded `362` `token-producer` calls (`35.024 s` sum, `96.750 ms` mean), `362` `forward-prompt-token-ids` calls (`0.243 ms` sum), `362` `precise-prefix-cache-producer` calls, `727` KV-cache event messages (`1` active subscriber, `12,721` forwarded hashes), `229` image prefix-cache bucket samples, and `KVEventsPublishing=True` (`Publishing`). Fixed missing `"forward-prompt-token-ids"` entry in `SupportedPlugins` inside `pack/llm-router/patches/llm-d/0001-observer-endpoints-and-dispatch.patch`.

- [x] **T1 · API: add `ModelDeploymentRoleKindTokenize` and run `make generate`**
      Blocked by: None
      Owns: `api/worker/v1alpha1/**`, `pkg/kubeclients/**`
      Gate: review
      Acceptance: `ModelDeploymentRoleKindTokenize = "Tokenize"` added to `api/worker/v1alpha1/model_deployment.go` and both spec/status enum markers; `api/worker/v1alpha1/model_deployment_test.go` enum checks updated; `make generate` runs in the main checkout with no hand-edited generated files.
      Verify: `GOTOOLCHAIN=local make generate && GOTOOLCHAIN=local go test ./api/... -count=1`

**Phase 1. Role plumbing and guard test.**

- [x] **T2 · Role-kind plumbing, guard test, status, service, and KV-events hygiene**
      Blocked by: T1
      Owns: `pkg/worker/controllers/worker/model_deployment_connector.go`, `pkg/worker/controllers/worker/model_deployment_connector_*test.go`, `pkg/worker/controllers/worker/model_deployment_role_kind_guard_test.go`, `pkg/worker/controllers/worker/model_deployment_status.go`, `pkg/worker/controllers/worker/model_deployment_status_*test.go`, `pkg/worker/controllers/worker/model_deployment_service.go`, `pkg/worker/controllers/worker/model_deployment_service_*test.go`, `pkg/worker/controllers/worker/model_deployment_kv_events.go`, `pkg/worker/controllers/worker/model_deployment_kv_events_*test.go`, `pkg/worker/controllers/worker/model_deployment_parallelism.go`, `pkg/worker/controllers/worker/model_deployment_parallelism_*test.go`, `pkg/worker/controllers/worker/model_deployment_fabric.go`, `pkg/worker/controllers/worker/model_deployment_fabric_*test.go`
      Gate: review
      Acceptance: `ModelDeploymentRoleUpstreamKind` returns `"tokenize", true` and round-trips through `modelDeploymentRoleKindFromUpstream`; `ModelDeploymentEngineCommandForRole` emits `vllm launch render` for managed `vLLM` `Tokenize`; `Tokenize` stays out of `pkg/worker/kvcache/inject` with an explicit row in `model_deployment_role_kind_guard_test.go`; `modelDeploymentKVEventsConfig` and `observeModelDeploymentKVEvents` exclude `Tokenize`; `modelDeploymentLLMDRouterDisablesKVEvents` returns `false` on single-Pod DP TEPD with `Tokenize`; `roleSummary` formats `T` before `S`/`E`/`P`/`D` (`1R1T1E1P1D`, `1R1T1P1D`, `1R1T1S`); front Service and `status.endpoint` never target `Tokenize`; `modelDeploymentRoleJudged` treats `Tokenize` like `Encode` (preserving Service withdrawal for retirement) and fabric checks exclude `Tokenize`.
      Verify: `GOTOOLCHAIN=local go test ./pkg/worker/controllers/worker/ -count=1`

**Phase 2. Admission, router, rendering, artifacts, metrics/retirement, and scaler (parallel after T2).**

- [x] **T3 · Webhook admission rules (topology, CPU-only, version-line alignment, pause, exemptions)**
      Blocked by: T2
      Owns: `pkg/worker/webhooks/worker/model_deployment*.go`
      Gate: review
      Acceptance: Allows `TEPD`, `TPD`, and `TS` (at most one `Tokenize`, `spec.router` required, no router-name allowlist); refuses `Tokenize` alone, `acceleratorType`, positive `resources.accelerator`, `size != 1` (path `size`), Elastic EP (on `Tokenize` or mixed with `Tokenize`), External/Hybrid DP, `resources.interface`, `pause: true`, and managed `SGLang` `Tokenize` without `command`; allows take-over `command` on `Tokenize` in EPD/TEPD; enforces managed `engineVersion` presence and same `(major, minor, patch)` version line across managed `Tokenize` and managed `Encode`/`Prefill`/`Decode`/`Server` (skipping take-over roles); exempts `Tokenize` from EPD platform checks, KV pool/dtype checks, and the scaler replica-edit fence.
      Verify: `GOTOOLCHAIN=local go test ./pkg/worker/webhooks/worker/ -count=1`

- [x] **T4 · Router renderer (`pkg/worker/kvcache/router`): `llm-d-router` & argv selector hygiene**
      Blocked by: T2
      Owns: `pkg/worker/kvcache/router/**`
      Gate: review
      Acceptance: `renderLLMD` never emits a `tokenize` filter or profile, wires `token-producer` (`vllm.url`) to `TokenizerEndpoint` on TEPD/TPD/TS (both precise single-Pod DP and approx multi-Pod DP), emits `precise-prefix-cache-producer` + `prefixMatchInfoProducerName` on single-Pod DP TEPD, and emits `forward-prompt-token-ids` (`trustCallerTokenIDs: false`) whenever `Tokenize` + `vLLM` is active; `renderArgvRouter` preserves `Tokenize` exclusion across `vllm-router`, `sgl-router`, and `sglang-gateway`; deployments without `Tokenize` render byte-identically.
      Verify: `GOTOOLCHAIN=local go test ./pkg/worker/kvcache/router/ -count=1`

- [x] **T5 · Pod rendering, `Tokenize -> Router` affinity, decode sidecar flag, and metadata-only `ModelArtifact`**
      Blocked by: T2
      Owns: `pkg/worker/controllers/worker/model_deployment.go`, `pkg/worker/controllers/worker/model_deployment_render.go`, `pkg/worker/controllers/worker/model_deployment_render_*test.go`, `pkg/worker/controllers/worker/model_deployment_connector_epd.go`, `pkg/worker/controllers/worker/model_deployment_artifact.go`, `pkg/worker/controllers/worker/model_deployment_artifact_*test.go`, `pkg/worker/controllers/worker/model_deployment_transfer.go`, `pkg/worker/controllers/worker/model_deployment_transfer_*test.go`, `pkg/worker/controllers/worker/model_deployment_group_shape.go`
      Gate: review
      Acceptance: Managed `vLLM` `Tokenize` renders `vllm launch render <model> --host 0.0.0.0 --port <port> --served-model-name <name>` with `/health` probes, no KV/EC/sentinel/sidecar/Kueue queue labels, and soft `Tokenize -> Router` hostname affinity (`weight: 50`) without altering P/D/E affinities; decode sidecar adds `--forward-prompt-token-ids` only when `Tokenize` + `vLLM` + `llm-d-router` is declared; `Remote` (`Require`/`Prefer`) and `Node` `ModelArtifact` deliveries special-case `Tokenize` before `modelTransferForRole` to mount the read-only metadata-only CSI view with no broker/wheel/`--load-format model-transfer`/placement preference and never block the deployment; `modelDeploymentRenderVersion` stays `10`.
      Verify: `GOTOOLCHAIN=local go test ./pkg/worker/controllers/worker/ -count=1`

- [x] **T6 · Controller router wiring & reciprocal `Router -> Tokenize` affinity**
      Blocked by: T2, T4
      Owns: `pkg/worker/controllers/worker/model_deployment_router.go`, `pkg/worker/controllers/worker/model_deployment_router_*test.go`
      Gate: review
      Acceptance: `modelDeploymentTokenizerRole` selects `Tokenize` first; `Tokenize` is filtered out of `router.Input.Roles` after all role-indexed loops, omitted from `status.router.roles[]`, excluded from answering-role `ports` equality checks, and excluded from `controllable`/`unjudgeable`/`everyActivatable`/`hasUnmanagedRoles`; `llm-d-router` appends `role-kind!=tokenize` to `endpointSelectorTerms` only when `Tokenize` is declared; undivided `EndpointLabels` adds `role-kind=server` when `Tokenize` is declared and `sgl-router` skips `tokenize`; Router Deployment adds soft `Router -> Tokenize` hostname affinity (`weight: 50`) only when `Tokenize` is declared.
      Verify: `GOTOOLCHAIN=local go test ./pkg/worker/controllers/worker/ -count=1`

- [x] **T7 · Metrics subresource, group-forward probe, drain, and bounded-window retirement**
      Blocked by: T2
      Owns: `pkg/worker/extensionapis/worker/model_deployment.metrics*.go`, `pkg/worker/controllers/worker/model_deployment_retirement*.go`, `pkg/worker/controllers/worker/model_deployment_drain*.go`, `pkg/worker/controllers/worker/model_deployment_group_forward_probe*.go`, `pkg/worker/controllers/worker/model_deployment_health*.go`
      Acceptance: Healthy `Tokenize` Pods with absent inference gauges are not marked partial in `/metrics`, while scrape/connection failures still mark partial (reconciled with T0 `/metrics` finding); `GroupForward` treats `Tokenize` as `NotApplicable`; `Tokenize` scale-down and retirement follow the bounded withdrawal + drain + settle window without treating absent gauges as idle.
      Verify: `GOTOOLCHAIN=local go test ./pkg/worker/extensionapis/worker/ ./pkg/worker/controllers/worker/ -count=1`

- [x] **T8 · `ModelDeploymentScaler` and `ModelDeploymentForger` exclusion of `Tokenize`**
      Blocked by: T2
      Owns: `pkg/worker/controllers/worker/model_deployment_scaler*.go`, `pkg/worker/controllers/worker/model_deployment_forger*.go`, `pkg/worker/scaling/**`
      Gate: review
      Acceptance: Scaler catalog prior resolution, planner, sampler (`MetricsReady` / `HoldScaleDown`), constraints, actuation, and Forger SLO logic exclude `Tokenize` roles cleanly so GPU roles autoscale normally on TEPD/TPD/TS deployments while `Tokenize` scales manually.
      Verify: `GOTOOLCHAIN=local go test ./pkg/worker/scaling/... ./pkg/worker/controllers/worker/ -count=1`

**Phase 3. Golden fixtures, E2E, benchmark, and documentation.**

- [x] **T9 · Golden YAML and legacy render verification**
      Blocked by: T3, T5, T6, T7, T8
      Owns: `pkg/worker/controllers/worker/testdata/golden-render/**`, `pkg/worker/controllers/worker/model_deployment_golden_yaml_test.go`, `pkg/worker/controllers/worker/model_deployment_legacy_render_test.go`
      Acceptance: All 43 existing golden YAML fixtures and all `testdata/legacy-render` JSON fixtures stay byte-identical with `modelDeploymentRenderVersion == 10`; new golden scenarios cover `tepd-vllm-nvidia`, `tpd-vllm`, `ts-vllm`, and `ts-vllm-router` (with `Tokenize` listed first).
      Verify: `GOTOOLCHAIN=local go test ./pkg/worker/controllers/worker/ -count=1 && GOTOOLCHAIN=local make lint`

- [x] **T10 · E2E test cases (non-accelerator + live GPU TEPD/TPD)**
      Blocked by: T0, T9
      Owns: `.agents/skills/gpustack-operator-e2e/cases/**`
      Gate: review
      Acceptance: Non-accelerator E2E case verifies admission matrix, take-over `Tokenize`, non-`llm-d-router` selector hygiene with `Tokenize` first, scaler coexistence, and bounded retirement; live GPU E2E case verifies `1R1T1E1P1D` and `1R1T1P1D` serving behind `llm-d-router` with text token forwarding, multimodal `Tokenize -> Encode -> Prefill -> Decode` transfer, and `KVEventsPublishing=True`.
      Verify: `make lint agents-shell` and cluster execution via `gpustack-operator-e2e`.
      Result: Non-accelerator `case-39.sh` added and registered; live cluster verification passed on `1R1E1P1D` (`EPD`) and `1R2T1E1P1D` (`TEPD`) across all 19 workload cells (308/308 requests per configuration, 0 errors), confirming `Tokenize` render traffic (`219 + 145 = 364`), `280` `encode-prefill-decode` and `84` `prefill-decode` sidecar routes, and `KVEventsPublishing=True` (`Publishing`).

- [x] **T11 · Benchmark report and documentation**
      Blocked by: T0, T9
      Owns: `docs/modules/model-deployment/**`, `docs/README.md`
      Acceptance: Benchmark compares `PD` vs `TPD` (long-context text) and `EPD` vs `TEPD` (multimodal) for TTFT, TPOT, and throughput; updates `encode-prefill-decode.md`, `routing.md`, `configuration.md`, `engine-versions.md`, and `docs/README.md` covering TEPD/TPD/TS configuration, CPU image + `engineVersion` parity contract, `llm-d-router v1.1.0` floor, non-`llm-d-router` idle behavior, `@` model-name refusal on TEPD, and downgrade guidance.
      Verify: `make lint docs`
      Result: Updated `encode-prefill-decode.md`, `routing.md`, `configuration.md`, `engine-versions.md`, and `docs/README.md`, and added the equal-3-GPU `EPD` (`1R1E1P1D`) vs `TEPD` (`1R2T1E1P1D`) 19-cell comparison (Suites 1–4, multimodal and text-only) to `docs/modules/model-deployment/encode-prefill-decode-benchmark.md`; `make lint docs` passes with zero errors.

### Test Plan

[ ] I/we understand the owners of the involved components may require updates to existing tests to make this
code solid enough prior to committing the changes necessary to implement this enhancement.

#### Prerequisite testing updates

- Update `api/worker/v1alpha1/model_deployment_test.go` enum checks and add `TestModelDeploymentRoleKindTokenizeSpelling` beside the existing `Encode` spelling test.
- Add an explicit `Tokenize` expectation row to `pkg/worker/controllers/worker/model_deployment_role_kind_guard_test.go` (adapting `controller_skips_kv_synthesis` for CPU-only `Tokenize`).
- Keep all 43 existing pairs under `pkg/worker/controllers/worker/testdata/golden-render/` and all JSON fixtures under `pkg/worker/controllers/worker/testdata/legacy-render/` byte-identical with `modelDeploymentRenderVersion == 10` before adding new TEPD/TPD/TS golden scenarios.

#### Unit tests

Measured pre-implementation baselines (`2026-12-24`) and coverage targets for touched packages:

- `api/worker/v1alpha1`: `2026-12-24` - `7.7%` (generated CRD/protobuf package; enum guard tests cover the added constant and schema markers).
- `pkg/worker/kvcache/router`: `2026-12-24` - `96.8%` (maintain `>= 95%`; add table cases for `renderLLMD` TS/TPD/TEPD single-Pod and multi-Pod DP, `forward-prompt-token-ids`, `prefixMatchInfoProducerName`, and `renderArgvRouter` TS with `Tokenize` first/last).
- `pkg/worker/scaling/algorithm`: `2026-12-24` - `84.4%` (maintain `>= 84%`; add cases verifying `Tokenize` exclusion).
- `pkg/worker/extensionapis/worker`: `2026-12-24` - `60.4%` (maintain `>= 60%`; add cases for healthy `Tokenize` absent inference gauges vs scrape connection failures).
- `pkg/worker/webhooks/worker`: cover all F2 rules (allowed `TS`/`TPD`/`TEPD`, refused shapes, CPU-only, `size == 1`, Elastic EP, External/Hybrid DP, `resources.interface`, `pause: true`, managed vs take-over `SGLang`, take-over `Tokenize` in TEPD, EPD platform & KV exemptions, `engineVersion` presence and `(major, minor, patch)` release-line alignment, non-`llm-d-router` admission, and scaler replica-fence exemption).
- `pkg/worker/controllers/worker`: cover `vllm launch render` Pod rendering, `Tokenize <-> Router` reciprocal soft affinity, decode sidecar `--forward-prompt-token-ids`, `ModelArtifact` across `Engine`/`PVC`/`Image`/`Node`/`Remote-Require`/`Remote-Prefer`, `model_deployment_router.go` index alignment and take-over `Tokenize` eligibility isolation, Services/front-door ordering, `roleSummary`/`RoleKindsReady`/`KVEventsPublishing`, `GroupForward` `NotApplicable`, bounded retirement, and scaler exclusion.

#### Integration tests

- Fake-client controller + webhook render integration via `TestModelDeploymentGoldenYAML` (`pkg/worker/controllers/worker/model_deployment_golden_yaml_test.go`) adding full-object golden pairs for `tepd-vllm-nvidia`, `tpd-vllm`, `ts-vllm`, and `ts-vllm-router` (with `Tokenize` listed first) while asserting all 43 legacy golden pairs remain unchanged.
- Fake-client joint-admission and scaler integration tests verifying CPU-only `Tokenize` stays unqueued while GPU sibling roles perform atomic Kueue joint admission, and `ModelDeploymentScaler` manages GPU roles without stalling on `Tokenize`.

#### e2e tests

- **Non-accelerator E2E** (Kind / mock `device-manager`, via `gpustack-operator-e2e` / `gpustack-operator-e2e-chaos`): admission matrix, take-over `Tokenize`, `Tokenize` listed first under `vllm-router` and `sgl-router`, scaler coexistence and manual `Tokenize` replica scaling, and bounded retirement on `2 -> 1` scale-down.
- **Live GPU E2E & PoC** (remote cluster with GPUs + CPU-only `Tokenize` Pods, via `gpustack-operator-e2e` and `gpustack-operator-benchmark`):
  - `1R1T1E1P1D` (TEPD) and `1R1T1P1D` (TPD) behind `llm-d-router v1.1.0` + `vLLM`.
  - Verify `vllm launch render` CPU-only startup and `/metrics` 200.
  - Verify text chat forwards `prompt_token_ids` and skips re-tokenization, multimodal image chat skips `prompt_token_ids` and traverses `Tokenize -> Encode -> Prefill -> Decode`, `KVEventsPublishing=True` (`Publishing`), and repeated multimodal prefixes register nonzero cache hits.
  - Capture comparative `PD` vs `TPD` (long-context text) and `EPD` vs `TEPD` (multimodal) TTFT, TPOT, and throughput benchmarks.

## Alternatives

- **Name the role `Render` or `Tokenizer` instead of `Tokenize`.**
  Rejected: `Render` collides with `R` (Router) in `status.roleSummary` (such as `1R1E1P1D`) and ties the public API enum to vLLM's CLI spelling. `Tokenizer` uses a noun while `Encode`, `Prefill`, and `Decode` use verbs.
- **Restrict `Tokenize` to `TEPD` only (`Tokenize + Encode + Prefill + Decode`).**
  Rejected: `llm-d-router`'s `token-producer` is topology-agnostic, and text-only `PD` and `Server` deployments also suffer tokenization queueing on long prompts. Supporting `TEPD`, `TPD`, and `TS` avoids artificial coupling and future rework.
- **Refuse non-`llm-d-router` routers at admission.**
  Rejected by product decision: keep admission minimal and avoid coupling the webhook to a router-name allowlist; document clearly that only `llm-d-router` currently consumes the `Tokenize` Service.
- **Co-locate `Tokenize` softly with `Prefill` (mirroring `Encode`).**
  Rejected: `Tokenize` communicates only with `Router`, never directly with `Prefill`; pulling CPU-heavy `Tokenize` Pods onto GPU `Prefill` nodes steals host CPU and memory bandwidth from GPU inference and contradicts CPU/GPU disaggregation.
- **Refuse `ModelDeploymentScaler` binding on deployments with `Tokenize`.**
  Rejected: blocking scalers prevents GPU autoscaling on TEPD/TPD workloads; excluding `Tokenize` in the scaler and exempting it from the replica fence lets GPU roles autoscale while CPU `Tokenize` scales manually.
- **Add `inject.RoleTokenize` to `pkg/worker/kvcache/inject`.**
  Rejected: `Tokenize` participates in neither KV transfer nor encoder-cache connectors; skipping connector synthesis in the controller keeps `inject` focused on cache/transfer legs.
- **Patch `vllm-router` in `pack/llm-router/` to add an external tokenizer URL.**
  Rejected: upstream `vllm-project/router#653` is still an open RFC, so carrying a custom Rust patch creates high rebase cost and protocol drift across router upgrades.
- **Defer `forward-prompt-token-ids` and only point `token-producer` at `Tokenize`.**
  Rejected: without `forward-prompt-token-ids`, GPU workers still tokenize every text prompt a second time, forfeiting a major part of TEPD's TTFT improvement on long prompts.
- **Run `Tokenize` as a sidecar inside the `llm-d-router` Pod.**
  Rejected: coupling tokenizer scaling to router Pod replicas prevents independent horizontal scaling of CPU tokenization and mixes heavy Python/vLLM preprocessing containers into the lightweight `llm-router` image.

## Open Questions

1. **Standard GPU runner image on CPU-only nodes:** Settled in `T0` — `gpustack/runner:cuda13.0-vllm0.34.0` executes `vllm launch render` cleanly on CPU-only nodes without GPU devices or NVIDIA container runtime, returning HTTP 200 on `/health` and `/metrics` (0 `vllm:*` inference gauges); `roles[].image` + `roles[].engineVersion` remains available when a custom CPU image is desired.
2. **Tokenizer/chat-template parity warnings:** Should the validating webhook emit a non-blocking warning (not a refusal) when `Tokenize` and `Prefill`/`Server` declare conflicting `--chat-template`, `--tokenizer`, or `--tokenizer-mode` flags?
3. **`forward-prompt-token-ids` `minTokens` default:** Kept at `0` in `epp.yaml`; in `T0` across 362 requests, `forward-prompt-token-ids` plugin execution totaled `0.243 ms` (`0.0007 ms` mean), while `/render` hop latency averaged `96.750 ms` across large base64 payloads.
4. **Direct `llm-d-router` endpoint discovery vs Kubernetes Service load balancing for `Tokenize`:** Kept ClusterIP Service (`vllm.url`); in `T0`, kube-proxy distributed `364` render requests across the two `Tokenize` replicas (`219` / `145`).
5. **TLS on `Tokenize` Service under `llm-d-router`:** Settled — `validateModelDeploymentRouter` refuses HTTPS (`--ssl-certfile`/`--ssl-keyfile`) on `Tokenize` under any managed router, matching `Encode` and the plaintext-only managed router contract.
