# Model Deployment Forger

A `ModelDeploymentForger` (`mdf`) automates single-GPU kernel specialization for one
`ModelDeployment`. It probes live bottlenecks, builds and verifies candidate kernels in a
`ForgeSandbox` `Pod`, stores verified bundles in `NodeModelStore` as `ModelKernelArtifact`
(`mkart`) objects, and promotes them with canary checks.

![Model deployment forging workflow](/gpustack-operator/v0.14.0-rc2/docs/assets/diagrams/model-deployment-forger.svg)

<!--
flowchart LR
    PROBE["1. Probe: 3-5 step sentinel trace, top single-GPU ops"] ->|distill| SANDBOX["2. Forge and Verify: ForgeSandbox Pod, forge-runner, forge-verifier"]
    SANDBOX ->|ingest| PUBLISH["3. Publish: NodeModelStore, mkart and mdfsa, Pin and Peer Sync"]
    PUBLISH ->|bind| PROMOTE["4. Promote: kernelArtifactRef, slot-1 canary SLO gate, rollback"]
    PROMOTE ->|roll out via CSI| PROBE
-->

## Contents

- [Configuration](#configuration)
- [Outputs and exports](#outputs-and-exports)
- [Rollout and coexistence](#rollout-and-coexistence)
- [Operations](#operations)
- [Limitations](#limitations)
- [Troubleshooting](#troubleshooting)

## Configuration

Each `ModelDeploymentForger` targets one `ModelDeployment` in the same namespace. Start in
`ObserveOnly` or `Shadow` to check bottleneck detection and sandbox verification before enabling
`Active`.

| Mode | Probe | `ForgeSandbox` and `mkart` | Target `ModelDeployment` |
|---|---|---|---|
| `ObserveOnly` | Runs 3–5 step probe | Skipped | Unchanged |
| **`Shadow`** | **Default**. Runs 3–5 step probe | Builds, verifies, and pins | Unchanged |
| `Active` | Runs 3–5 step probe | Builds, verifies, and pins | Promotes *`kernelArtifactRef`* |

### Recommended baseline

Most deployments start with auto-calibrated acceleration: set `mode: Active`, *`targetRef`*, a
relative *`targetImprovementPercent`* with optional *time to first token (TTFT)* and *inter-token
latency (ITL)* ceilings over `windowSeconds: 180`, *`sandbox.runner`*, and
`rollout.sloGate.enabled: true`. The runner image and settings below are placeholders because no
official runner release exists yet:

```yaml
apiVersion: worker.gpustack.ai/v1
kind: ModelDeploymentForger
metadata:
  name: qwen-decode-forger
  namespace: team-a
spec:
  targetRef:
    name: qwen-pd  # required, immutable; ModelDeployment in this namespace
  mode: Active
  roles:
    - name: decode  # target role: Server, Prefill, or Decode
      slo:
        windowSeconds: 180  # 3-minute rolling window; reduces warmup and burst noise
        targetImprovementPercent: "15"  # relative gain in (0, 100]; auto-calibrated
        ttftTargetMilliseconds: "1000"  # optional; omit for throughput-only workloads
        itlTargetMilliseconds: "40"  # optional; omit for throughput-only workloads
  sandbox:
    runner:
      image: registry.example.com/forge-runner:v0  # placeholder image
      imagePullPolicy: IfNotPresent
      executionMode: BrokeredIsolatedWorker  # default; Active blocks DevOnly
      command:
        - forge-runner
      args:
        - forge
      env:
        - name: FORGE_MODEL
          value: gpt-5
        - name: FORGE_PROVIDER_TOKEN
          valueFrom:
            secretKeyRef:
              name: llm-creds
              key: token
        - name: FORGE_LLM_BASE_URL
          value: https://llm.example.com/v1
      envFrom:
        - configMapRef:
            name: forger-config
  rollout:
    sloGate:
      enabled: true  # holds replacement slot 1 for canary Goodput and dispatch-hit checks
```

- **Omit explicit absolute throughput targets**: Do not set *`targetGenerationTokensPerSecond`*,
  *`targetRequestsPerSecond`*, or *`targetPromptTokensPerSecond`*. Explicit absolute targets
  override and disable *`targetImprovementPercent`* auto-calibration.
- **Keep tuning fields at defaults**: Omit *`metric`* (`Goodput`), *`scope`* (`Role`),
  *`latencyQuantile`* (`0.95`), *`maxErrorRate`* (`0.01`), and *`minSpeedupRatio`* (`1.05`) unless
  your workload requires stricter gates.
- **Mode vs runner mode**: *`spec.mode`* sets how far the loop runs; *`spec.sandbox.runnerMode`*
  selects `External` (default, your runner container) or `Mock` (built-in Go test helper).
- **Suspend and image allowlist**: Set *`spec.suspend`* to `true` to pause probing and release
  binding while keeping published artifacts. Administrators can restrict *`sandbox.runner.image`*
  prefixes with the `forger-allowed-runner-image-prefixes` `Setting`.

### Configuration scenarios

Apply a minimal diff to the baseline above when your deployment needs explicit SLAs, scaler
inheritance, or non-intrusive evaluation.

**Strict production SLA (explicit absolute target)** — Remove *`targetImprovementPercent`*, set
*`targetGenerationTokensPerSecond`* (or switch *`metric`* to `RequestsPerSecond` and set
*`targetRequestsPerSecond`*), and optionally tighten *`latencyQuantile`* or *`maxErrorRate`*:

```diff
 apiVersion: worker.gpustack.ai/v1
 kind: ModelDeploymentForger
 metadata:
   name: qwen-decode-forger
   namespace: team-a
 spec:
   roles:
     - name: decode
       slo:
         windowSeconds: 180
-        targetImprovementPercent: "15"
+        # metric: RequestsPerSecond  # pair with targetRequestsPerSecond for RPS SLAs
+        targetGenerationTokensPerSecond: "120"
         ttftTargetMilliseconds: "1000"
         itlTargetMilliseconds: "40"
+        latencyQuantile: "0.99"  # optional; default: 0.95
+        maxErrorRate: "0.005"  # optional; default: 0.01
```

**Bound `ModelDeploymentScaler` inheritance** — Remove the entire *`roles[].slo`* block so the
forger inherits role throughput, *TTFT*/*ITL* ceilings, *`latencyQuantile`*, and the stable window
from a bound `ModelDeploymentScaler`:

```diff
 apiVersion: worker.gpustack.ai/v1
 kind: ModelDeploymentForger
 metadata:
   name: qwen-decode-forger
   namespace: team-a
 spec:
   roles:
     - name: decode
-      slo:
-        windowSeconds: 180
-        targetImprovementPercent: "15"
-        ttftTargetMilliseconds: "1000"
-        itlTargetMilliseconds: "40"
```

**Non-intrusive evaluation (`ObserveOnly` and `Shadow`)** — Both modes leave the target
`ModelDeployment` unchanged and omit *`rollout.sloGate`*.

In `ObserveOnly`, the forger runs probes only and skips `ForgeSandbox` `Pod`s, so *`sandbox.runner`*
is also optional. Because `ObserveOnly` does not mutate target `Pod`s or inject
`stage-engine-plugin`, probing requires a pre-staged `ForgeEnginePlugin/v1` bundle when
`forger-enable-engine-plugin` is `true`:

```diff
 apiVersion: worker.gpustack.ai/v1
 kind: ModelDeploymentForger
 metadata:
   name: qwen-decode-forger
   namespace: team-a
 spec:
   targetRef:
     name: qwen-pd
-  mode: Active
+  mode: ObserveOnly  # probes only; no target Pod mutation or stage-engine-plugin injection
   roles:
     - name: decode
       slo:
         windowSeconds: 180
         targetImprovementPercent: "15"
-  sandbox:
-    runner:
-      image: registry.example.com/forge-runner:v0
-  rollout:
-    sloGate:
-      enabled: true
```

In `Shadow`, keep *`sandbox.runner`* and omit *`rollout.sloGate`*. The forger builds, verifies,
and publishes `ModelKernelArtifact`s without rolling them out to production `Pod`s:

```diff
 apiVersion: worker.gpustack.ai/v1
 kind: ModelDeploymentForger
 metadata:
   name: qwen-decode-forger
   namespace: team-a
 spec:
   targetRef:
     name: qwen-pd
-  mode: Active
+  mode: Shadow  # forges and verifies ModelKernelArtifacts without production rollout
   roles:
     - name: decode
       slo:
         windowSeconds: 180
         targetImprovementPercent: "15"
-  rollout:
-    sloGate:
-      enabled: true
```

### Calibrating SLO targets

Local SLO checks read `/gpustack/v1/goodput_window` over the rolling *`windowSeconds`* (default
`60` s), not offline benchmark averages.

- **Auto-calibration**: With *`targetImprovementPercent`* (`(0, 100]`) and no explicit absolute
  throughput target, the operator clamps the gain to `S / (2 - S)`, pins it in
  `status.roles[].sloState.calibratedTarget` per `binding.term` (never mutating `spec`), exports
  `gpustack_forger_slo_target`, and starts `Forging`.
- **Post-ready warmup guard**: Whenever an SLO or *`rollout.sloGate`* is configured, the operator
  waits for the leader `Pod`'s `Ready` age to reach *`windowSeconds`* before calibrating targets,
  recording `promotedGoodputBaseline`, evaluating deficits, or skipping via
  `SLOGapUnreachableByKernel`.
- **Target precedence**: Explicit *`targetGenerationTokensPerSecond`*, *`targetRequestsPerSecond`*,
  or *`targetPromptTokensPerSecond`* — or targets inherited from a bound `ModelDeploymentScaler`
  when *`roles[].slo`* is omitted — always override *`targetImprovementPercent`*.
- **Optional latency ceilings (*`ttftTargetMilliseconds`* and *`itlTargetMilliseconds`*)**: Both
  fields are optional. Omitting them disables latency ceiling checks while keeping throughput
  targets and *`maxErrorRate`* (default `<= 0.01`) enforced. Omit both or use loose ceilings for
  offline batch and long-context throughput-only workloads.
- **Interactive serving ceilings**: For interactive workloads, set business-SLA ceilings such as
  *TTFT* `500–1500 ms` and *ITL* `30–50 ms`, or tighten the steady-state `p95` plateau from the
  Forger Grafana dashboard by `15%–30%`. Checks evaluate *`latencyQuantile`* (default `0.95`,
  using per-request P95 SSE *ITL* when `generation_tokens >= 2`) and require the 95% upper
  confidence bound (`ci_high <= target`) plus per-request joint compliance.
- **Avoid offline `p50` *time per output token (TPOT)***: Never paste offline mean or median
  (`p50`) *TPOT* into *`itlTargetMilliseconds`*. Under mixed-length traffic and concurrent prefill
  bursts, rolling `p95` *ITL* and its `ci_high` bound sit noticeably higher than median *TPOT*,
  which collapses Goodput.

### Full field reference

The manifest below shows all optional `ModelDeploymentForger` fields and their defaults:

```yaml
apiVersion: worker.gpustack.ai/v1
kind: ModelDeploymentForger
metadata:
  name: qwen-decode-forger
  namespace: team-a
spec:
  targetRef:
    name: qwen-pd  # required, immutable; ModelDeployment in this namespace
  mode: Active  # optional, default: Shadow; enum: ObserveOnly, Shadow, Active
  suspend: false  # optional, default: false; true pauses work and releases binding
  roles:
    - name: decode  # target role: Server, Prefill, or Decode
      maxKernelsPerGeneration: 4  # optional, default: 4; range 1..16
      minSpeedupRatio: "1.05"  # optional, default: 1.05; minimum 1.01
      slo:  # optional; overrides targets derived from a bound ModelDeploymentScaler
        scope: Role  # default: Role; enum: Role, Deployment
        windowSeconds: 60  # range 10..3600; default: 60
        metric: Goodput  # default: Goodput; also Generation/Prompt/TotalTokensPerSecond, RequestsPerSecond
        targetGenerationTokensPerSecond: "120"  # optional; overrides targetImprovementPercent
        ttftTargetMilliseconds: "500"  # optional; evaluated at latencyQuantile (default: 0.95)
        itlTargetMilliseconds: "40"  # optional; maxErrorRate defaults to 0.01
        latencyQuantile: "0.95"  # optional, default: 0.95; range (0, 1]
        maxErrorRate: "0.01"  # optional, default: 0.01; range [0, 1]
      promoteArtifact:  # optional; promote an existing verified mkart without ForgeSandbox
        name: qwen-decode-forger-decode-gen-1  # ModelKernelArtifact in this namespace
        requestID: retry-1  # optional idempotency token (defaults to name); change to retry
  probe:
    steps: 4  # optional, default: 4; range 3..5
    cooldownSeconds: 600  # optional, default: 600; minimum 60 s between passes
    minActiveRequests: 1  # optional, default: 1; set 0 to probe idle replicas
  sandbox:
    runnerMode: External  # optional, default: External; enum: External, Mock
    runner:  # required in Shadow/Active with External; omit in Mock
      image: registry.example.com/forge-runner:v0  # placeholder image
      imagePullPolicy: IfNotPresent
      executionMode: BrokeredIsolatedWorker  # default; Active blocks DevOnly
      command:
        - forge-runner
      args:
        - forge
      env:
        - name: FORGE_MODEL
          value: gpt-5
        - name: FORGE_PROVIDER_TOKEN
          valueFrom:
            secretKeyRef:
              name: llm-creds
              key: token
        - name: FORGE_LLM_BASE_URL
          value: https://llm.example.com/v1
      envFrom:
        - configMapRef:
            name: forger-config
    priorityClassName: forge-batch  # optional Kueue priority class
    activeDeadlineSeconds: 4500  # optional, default: 4500; range 60..14400
    outputSizeLimit: 2Gi  # optional, default: 2Gi; range 64Mi..16Gi
    tmpSizeLimit: 4Gi  # optional, default: 4Gi; range 2Gi..32Gi
    imagePullSecrets:  # optional; merged after target role imagePullSecrets
      - name: runner-regcred
    resources:
      cpu: "8"
      ram: 32Gi
      localStorage: 20Gi
  rollout:
    maxRetainedGenerations: 3  # optional, default: 3; range 1..16
    failureTimeoutSeconds: 600  # optional, default: 600; auto-rollback deadline
    sloGate:  # optional; holds replacement slot 1 for Goodput verification
      enabled: true
      observationWindowSeconds: 120  # range 10..3600; default: 60
      minSamples: 32  # range 1..1000000; default: 30
      maxGoodputRegressionPercent: "3"  # range 0..100; default: 2
      requireKernelDispatchHits: true  # default: true
      maxInconclusiveWindows: 2  # range 1..32; default: 3
      maxReopenAttempts: 3  # range 0..32; default: 3
      reopenWindowSeconds: 86400  # range 60..604800; default: 86400
```

### Sandbox runner

In `Shadow` or `Active` mode, the operator launches one Kueue-admitted `ForgeSandbox` `Pod` on the
target role's GPU architecture. `forge-runner` generates candidate kernels, and an independent
`forge-verifier` container checks correctness and *`minSpeedupRatio`* on the sandbox GPU.

- **Runner-only overrides**: *`sandbox.runner`* (`command`, `args`, `env`, `envFrom`) applies only
  to the runner container, never to the verifier.
- **Reserved variables**: Do not declare `GPUSTACK_FORGE_*` names in *`env`* or *`envFrom`*
  prefixes; the operator injects input, output, state, engine image, and knowledge-pack paths.
- **Execution modes**: Set *`sandbox.runner.executionMode`* to `BrokeredIsolatedWorker` (default)
  or `BrokeredTemplateParameterized` for `Active` promotion. `DevOnly` blocks `Active` promotion.
- **Hardened sandbox**: Containers run non-privileged with a read-only root filesystem, a bounded
  `/tmp` volume, and no container runtime. Images keep their default `USER`.
- **Engine plugin slot (`ForgeEnginePlugin/v1`)**: `gpustack-engine-sentinel` is an op-agnostic
  slot harness. With `forger-enable-engine-plugin: true` (default), `stage-engine-plugin` copies
  the runner's SHA-256-verified plugin from `/opt/gpustack/engine-plugin` to
  `/var/run/gpustack/forge/plugin`. Without a staged plugin, probing and verification fail closed
  (`ENGINE_PLUGIN_REQUIRED`), and serving dispatch skips forged kernels (using stock kernels).
- **True engine baselines and baseline honesty**: In `External` mode with plugins enabled, a
  fail-open `forge-baseline` init container measures clean-engine per-bucket latencies into a
  read-only `GPUSTACK_FORGE_BASELINE_FILE` (`engine-baselines.json`) before `forge-runner` runs,
  complementing live Kineto `bucketBaselineLatenciesUs` and `modelProfile` in `forge-request.json`.
  `forge-verifier` never mounts `forge-baseline` and rejects any `pytorch_fallback` verification
  baseline (`PYTORCH_FALLBACK_BASELINE_REJECTED`).
- **Mock testing (test-only)**: `External` is the default and production runner mode. Set
  *`sandbox.runnerMode`* to `Mock` and omit *`sandbox.runner`* strictly for Go/controller tests
  without an external runner image; `Mock` exercises Go `model-forger mock` / `model-forger verify`
  rather than the Python `ForgeEnginePlugin/v1` verifier.

The runner reports results through its exit code and `/dev/termination-log`:

| Exit code | Meaning | Operator action |
|---|---|---|
| `0` | Kernels emitted and runner-checked | Runs independent `forge-verifier` and publishes on pass. |
| `1` | No kernel passed | Marks generation `Skipped` (`RunnerNoKernel`) and waits for cooldown. |
| `2` or `3` | Invalid input or vendor mismatch | Sets `RunnerMisconfigured=True` and pauses until *`spec.sandbox.runner`* changes. |
| Non-zero with `BUDGET_EXHAUSTED` | Runner budget exhausted | Sets `Blocked=True` (`BudgetExhausted`) and pauses until *`spec.sandbox`* changes. |

Editing a referenced `Secret` or `ConfigMap` does not change the runner fingerprint. To resume
after `RunnerMisconfigured`, edit *`spec.sandbox.runner`*.

Each `ForgeSandbox` `Pod` consumes one accelerator unit plus optional host *`cpu`*, *`ram`*, and
*`localStorage`* under *`sandbox.resources`*:

| Allocation mode | Resource fields | Guidance |
|---|---|---|
| **`Exclusive`** | Omit slicing and partitioning fields | **Default**. Requests `1` whole card for deterministic verification timing. |
| `Partitioned` | Set *`acceleratorPartitionedProfile`* (for example, `"3g.40gb"`) | Requests `1` hardware partition; cannot combine with slicing. |
| `Sliced` | Set *`acceleratorSlicedMemoryPercentage`* (`1`–`100`) and optional *`acceleratorSlicedCoresPercentage`* (`0`–`100`) | Requests `1` software slice; neighbor load can affect timing. |

### Knowledge pack mounts

Mount up to `16` read-only knowledge packs into the runner container at
`/var/run/gpustack/forge/kb/<name>` under *`spec.sandbox.knowledgePacks[]`*:

```diff
 apiVersion: worker.gpustack.ai/v1
 kind: ModelDeploymentForger
 metadata:
   name: qwen-decode-forger
   namespace: team-a
 spec:
   sandbox:
+    knowledgePacks:
+      - name: cuda-reference
+        source:
+          artifactRef:
+            name: cuda-kb-artifact
+      - name: triton-patterns
+        source:
+          image:
+            reference: registry.example.com/kb/triton@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
```

- **Hub artifacts (`source.artifactRef`)**: Reference a same-namespace `HuggingFace` or
  `ModelScope` `ModelArtifact`. Unready caches hold launches with `KnowledgePackNotReady`.
- **OCI images (`source.image`)**: Pin a `@sha256:<64hex>` digest. Requires Kubernetes `1.35+` and
  containerd `2.1+` and obeys `forger-allowed-knowledge-pack-image-prefixes`.
- **Scope and re-forge**: Packs mount only on the runner container. Changing a resolved pack digest
  reopens previously covered kernels.

### Sandbox network egress

`ForgeSandbox` network isolation is opt-in through the cluster-wide `network-isolation-pod-cidrs`
`Setting` (`worker.networkIsolationPodCIDRs` in Helm values). When blank, the operator renders no
`NetworkPolicy`.

When set, the operator reconciles `gpustack-forger-sandbox-isolation` in every non-reserved
namespace. It allows metrics ingress only from the operator namespace, DNS egress, operator broker
egress, and external egress outside the configured pod CIDRs.

Pod CIDRs alone do not block node IPs, Kubernetes service CIDRs, or cloud metadata
(`169.254.169.254/32`). Include extra blocked CIDRs in `network-isolation-pod-cidrs` or add a
companion egress `NetworkPolicy` targeting `app.kubernetes.io/component: forge-sandbox`:

```yaml
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: forge-sandbox-egress
  namespace: team-a
spec:
  podSelector:
    matchLabels:
      app.kubernetes.io/name: model-deployment-forger
      app.kubernetes.io/component: forge-sandbox
  policyTypes:
    - Egress
  egress:
    - to:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: kube-system
          podSelector:
            matchLabels:
              k8s-app: kube-dns
      ports:
        - protocol: UDP
          port: 53
        - protocol: TCP
          port: 53
    - to:
        - namespaceSelector:
            matchLabels:
              kubernetes.io/metadata.name: egress-system
          podSelector:
            matchLabels:
              app.kubernetes.io/name: https-proxy
      ports:
        - protocol: TCP
          port: 3128
```

## Outputs and exports

A `ModelDeploymentForger` publishes immutable `ModelKernelArtifact` (`mkart`) bundles into
`NodeModelStore`. Optional campaign state (`ModelDeploymentForgerStateArtifact`, `mdfsa`) and async
OCI registry exports never alter the serving kernel delivery path.

![ModelDeploymentForger generated resources and consumption](/gpustack-operator/v0.14.0-rc2/docs/assets/diagrams/model-deployment-forger-resources.svg)

<!--
flowchart LR
    MDF["ModelDeploymentForger (mdf): input ConfigMap, ForgeSandbox Pod, usage"] ->|publish| MKART["ModelKernelArtifact (mkart): immutable kernel bundle, Peer Sync, OCI export"]
    MDF ..>|snapshot| MDFSA["ModelDeploymentForgerStateArtifact (mdfsa): immutable campaign snapshot"]
    MKART ->|CSI mount| SERVING["ModelDeployment Pods: RO CSI kernels"]
    MDFSA ..>|warm start| NEXT["Next ForgeSandbox (Gen N+1): RO CSI previous-state"]
-->

### Artifact storage and reuse

Forged kernels and campaign snapshots are never stored in `ConfigMap`s or `Secret`s. By default,
`model-manager` ingests them into the seed `Node`'s local `NodeModelStore` cache
(`/var/lib/gpustack/models/published/<digest>` under the configured `--cache-root`):

| Artifact | Storage location | Reuse path | Retention and durability |
|---|---|---|---|
| `ModelKernelArtifact` (`mkart`, `nodeStore`) | Node-local `NodeModelStore` (`Kind: Kernel`), pinned on seed and serving `Node`s | Replicated across matching GPU `Node`s by Peer Sync and mounted read-only at `/var/lib/gpustack/kernels` via `model.csi.gpustack.ai` whenever *`spec.roles[*].kernelArtifactRef`* points to it | Survives serving `Pod` restarts, scale-outs, and `forger` *`suspend: true`*; retains up to *`rollout.maxRetainedGenerations`* (default `3`). Lost if the node cache or cluster is wiped unless exported. |
| `ModelDeploymentForgerStateArtifact` (`mdfsa`, `nodeStore`) | Node-local `NodeModelStore` (`Kind: ForgeState`), pinned on `seedNode` while referenced by `status.roles[].forgeStateRef` | Mounted read-only at `/var/run/gpustack/forge/previous-state` (`GPUSTACK_FORGE_PREVIOUS_STATE_DIR`) on the next `ForgeSandbox` for warm-start resume; never bindable as *`kernelArtifactRef`* | Pruned with its generation's `mkart` once no longer referenced by `forgeStateRef`. Lost if the node cache or cluster is wiped unless exported. |
| External export / import (`registryExport`, `spec.source.image`, `spec.source.huggingFace`) | External OCI 1.1 container registry or commit-pinned Hugging Face repository | Import into any cluster as a `ModelKernelArtifact` (*`spec.source.image`* or *`spec.source.huggingFace`*) and reference it in *`spec.roles[*].kernelArtifactRef`* | Survives node replacement and cluster teardown independently of `NodeModelStore`. |

- **Automatic reuse across restarts and scale-outs**: While *`spec.roles[*].kernelArtifactRef`*
  binds a `ModelKernelArtifact`, new or restarted serving replicas mount the same bundle via CSI
  and Peer Sync without re-running `ForgeSandbox`. Suspending the forger (*`spec.suspend: true`*)
  preserves published artifacts and keeps active serving mounts intact.
- **Compatibility boundary (`LocalKernelKey`)**: Kernels match on
  `<engine>/<engineVersion(major.minor)>/<manufacturer>/<arch>/<opFamily>/<signatureHash16>`,
  hashing only static per-rank dimensions (after TP/EP sharding) and excluding dynamic axes such as
  `batch` or `seq_len`. Engine patch upgrades (`0.8.5` → `0.8.6`) reuse existing bundles; minor
  upgrades, GPU architecture changes, or TP/EP edits trigger re-forging.
- **Pin protection and quarantine**: Active, rollback, and latest `forgeStateRef` digests stay
  pinned in `NodeModelStore.spec.pinned` so watermark GC does not evict them. `Hard`-quarantined
  artifacts release their seed pin immediately; `Soft`-quarantined artifacts keep their seed pin
  while retained within *`rollout.maxRetainedGenerations`* so verified bundles survive for explicit
  re-promotion. Quarantined artifacts are never automatically promoted or newly mounted.
- **Cross-cluster durability**: Because `nodeStore` lives on node disk, enable
  [Registry export](#registry-export) whenever forged kernels must outlive node wipes or be shared
  across clusters.

### Campaign state

Enable *`spec.sandbox.stateOutput`* so a runner can save campaign state across generations:

```diff
 apiVersion: worker.gpustack.ai/v1
 kind: ModelDeploymentForger
 metadata:
   name: qwen-decode-forger
   namespace: team-a
 spec:
   sandbox:
+    stateOutput:
+      enabled: true  # mounts writable state dir for forge-runner
+      sizeLimit: 256Mi  # optional, default: 256Mi; range 64Mi..1Gi
```

- **Required command**: In `External` mode, set *`sandbox.runner.command`* when *`stateOutput.enabled`*
  is `true` so state is captured even on non-zero exits.
- **Warm resume**: The operator publishes the state as an `mdfsa`, records
  `status.roles[].forgeStateRef`, and mounts it read-only into the next sandbox when available on
  candidate `Node`s.
- **Strict separation**: Serving `ModelDeployment`s cannot bind an `mdfsa` as
  *`roles[].kernelArtifactRef`*. A cold start with no prior state is valid.

### Registry export

Node cache Peer Sync already distributes forged kernels across `Node`s without a container
registry. Add *`spec.sandbox.registryExport`* only when you also want async OCI 1.1 backup copies:

```diff
 apiVersion: worker.gpustack.ai/v1
 kind: ModelDeploymentForger
 metadata:
   name: qwen-decode-forger
   namespace: team-a
 spec:
   sandbox:
+    registryExport:
+      profile: vendor-registry  # id of a ModelStore registryExport profile
```

Define the target registry profile on a cluster-scoped `ModelStore` (up to `8` profiles per store).
See [Model Store Operations](/gpustack-operator/v0.14.0-rc2/docs/modules/model-delivery/operations/index.md#modelstore-overrides) for node
selector ownership:

```yaml
apiVersion: worker.gpustack.ai/v1
kind: ModelStore
metadata:
  name: gpu-pool-store
spec:
  nodeSelector:
    matchLabels:
      accelerator: "true"
  registryExport:
    profiles:
      - id: vendor-registry
        endpoint: https://registry.example.com
        repositoryPrefix: gpustack/{namespace}/{forger}/{role}/{generation}
        credentialSecretRef:
          name: registry-push
          key: auth
        caBundleConfigMap:  # optional; omit to trust only the system root CA pool
          name: registry-ca
          key: ca.crt
        allowedAuthHosts:  # optional; extra HTTPS hosts for Bearer token realms
          - auth.example.com
```

- **Credential RBAC**: Store `username:password` in the operator-namespace `Secret` key and list
  the `Secret` name in Helm value `modelManager.registryExport.secretNames`.
- **Non-blocking pushes**: Exports run asynchronously on the seed `Node` and report outcomes in
  `NodeModelStore.status.registryExports[]`. A failed push never fails a generation.
- **Consuming exported images**: Create a new `ModelKernelArtifact` with a digest-pinned
  *`spec.source.image`* (`registry/repo@sha256:...`). Requires Kubernetes `1.35+` and containerd
  `2.1+`.

### Manual kernel artifacts

When no `ModelDeploymentForger` owns a `ModelDeployment`, tenants can import pre-built kernel
bundles into a `ModelKernelArtifact` using a 40-character commit SHA in *`spec.source.huggingFace`*
or a digest-pinned *`spec.source.image`*, then reference it in *`spec.roles[*].kernelArtifactRef`*.

## Rollout and coexistence

### Canary rollout

In `Active` mode, promoting a new `ModelKernelArtifact` replaces replicas one slot at a time with
a readiness gate:

- **Slot-1 canary**: The first replacement replica must pass readiness and report the target kernel
  digest before sibling replicas roll.
- **SLO canary gate**: When *`rollout.sloGate.enabled`* is `true`, slot 1 holds for
  *`observationWindowSeconds`* until *`minSamples`* requests confirm Goodput and dispatch hits.
- **Goodput measurement**: Goodput counts `2xx` completions meeting *TTFT* and *ITL* targets.
  Local checks enforce throughput, *TTFT*, *ITL*, and *`maxErrorRate`*.
- **Rollback and quarantine**: Readiness timeouts or SLO failures revert *`kernelArtifactRef`* and
  quarantine the `ModelKernelArtifact` with `status.quarantineSeverity` set to `Hard` or `Soft`.
  Inconclusive windows revert without quarantining.
- **Hard vs. Soft quarantine**: `Hard` faults (`KernelLoadError`, `UnsupportedKernelArtifact`,
  `KernelNotDispatched`, `CanaryPodCrash`, `SourceLost`, or unknown reasons) permanently block
  re-promotion. `Soft` rollbacks (`CanarySLORegression`, or crash-free `RolloutTimeout`) stay
  blocked from auto-mounting, keep their seed pin while retained, and allow explicit re-promotion.
- **Bounded reopen**: Changing *`roles[].slo`* or observing sustained Goodput deficit reopens
  covered kernels up to *`maxReopenAttempts`* times per *`reopenWindowSeconds`*.

### SLO canary gate

When *`rollout.sloGate.enabled`* is `true`, the operator does **not** inject synthetic requests.
After `forge-verifier` clears a `ModelKernelArtifact`, the operator mounts it onto replacement
slot 1, joins that replica to the serving Service, and lets `engine-sentinel` observe real
incoming traffic (or your own benchmark driver) for *`observationWindowSeconds`*.

| Environment | Recommended setting | Low-traffic behavior |
| --- | --- | --- |
| **Production with steady traffic** | `rollout.sloGate.enabled: true` | Protects live serving against regressions; genuine SLO failures roll back and quarantine the artifact. |
| **Low-traffic window** | `enabled: true`, lower *`minSamples`* or longer *`observationWindowSeconds`* | If samples stay below *`minSamples`*, the canary retries up to *`maxInconclusiveWindows`*, then reverts safely with `CanarySLOInconclusive` **without quarantining** the artifact. |
| **Offline or manual benchmark** | `rollout.sloGate.enabled: false` | Promotes immediately after `forge-verifier` passes and the replacement replica becomes `Ready`, without waiting for a traffic window. |

Because inconclusive traffic windows never quarantine the `ModelKernelArtifact`, a verified kernel
is not discarded just because traffic paused during rollout; it remains available for promotion
once traffic resumes or via explicit *`roles[*].kernelArtifactRef`*.

### Runtime coexistence

`ModelDeploymentForger` and `ModelDeploymentScaler` can bind the same `ModelDeployment` together:

- **Orthogonal bindings**: The forger fences *`roles[*].kernelArtifactRef`*, while the scaler
  fences *`roles[*].replicas`*.
- **Runtime holds**: The forger pauses probing and promotion during *`pause: true`*, unsynced
  *`runtimeControl`*, or active replica retirement.
- **Scale-down hold window**: During `Probing` and `Promoting`, `ModelDeploymentScaler` holds
  voluntary scale-downs while still allowing emergency scale-ups.
- **Pin protection**: Active and rollback kernel digests stay pinned in `NodeModelStore` so
  watermark eviction does not remove them mid-rollout.

## Operations

### Observing progress

Inspect the forger, generated artifacts, and target deployment status:

```bash
kubectl -n <ns> get mdf,mkart,mdfsa
kubectl -n <ns> describe mdf <forger-name>
kubectl -n <ns> get md <deployment> -o jsonpath='{range .status.conditions[*]}{.type}={.status} {.reason}: {.message}{"\n"}{end}'
```

Query persisted token/cost totals, SLO and canary progress, active attention alerts, rolling
ring-buffer history, and live sandbox progress (when the runner serves `:9095`) via the read-only
`metrics` subresource:

```bash
kubectl get --raw "/apis/worker.gpustack.ai/v1/namespaces/<ns>/modeldeploymentforgers/<name>/metrics" | jq .
```

- **Role progress**: `status.roles[].phase` steps through `Idle`, `Probing`, `Forging`,
  `Verifying`, `Publishing`, and `Promoting`, while `generations[0]` holds the latest outcome and
  usage summary.
- **Short-window history**: Every `gpustack-operator-worker` replica runs a bounded poller that
  retains up to `256` per-role samples (`historySource: "ring_buffer"`) so `/metrics` returns
  recent trends even without Prometheus.
- **Prometheus and Grafana**: The elected worker leader exports low-cardinality
  `gpustack_forger_*` gauges on `/metrics` using `forger_namespace` (`honor_labels: false` safe).
  Provision `deploy/gpustack-operator/chart/files/dashboards/forger-live-observability.json`
  (datasource `uid: prometheus`, dashboard `uid: gpustack-forger-live-observability`,
  `/etc/dashboards/forger/`); see [Observability](/gpustack-operator/v0.14.0-rc2/docs/operate/observability/index.md).
- **Standalone monitoring (dev/test only)**: Disabled by default so production clusters keep
  their own monitoring stack; enable with `--set observability.standaloneMonitoring.enabled=true`
  to deploy standalone Prometheus 3.5.1 and Grafana 12.2.4 with the Forger dashboard preloaded (see
  [Observability](/gpustack-operator/v0.14.0-rc2/docs/operate/observability/index.md)).
- **Lifecycle Events**: `kubectl describe mdf <name>` records `ProbeCompleted`, `SandboxCreated`,
  `ForgeStatePublished`, `KernelArtifactCreated`, `QuarantineCleared`, `RepromotionStarted`,
  `RepromotionSucceeded` (already active), `RepromotionRejected`, `PromotionStarted`, and
  `GenerationPromoted` or `GenerationRolledBack`.

### Extracting kernel source

Extract verified plain-text GPU kernel source code (`.cu`, `.hip`, or `.py`) from any resolved
forged or Hugging Face `ModelKernelArtifact` through the read-only `source` subresource without
SSH access or node cache inspection.

1. List forged artifacts in your namespace and inspect the `LocalKernelKey` entries inside an
   artifact:

   ```bash
   kubectl -n <ns> get mkart
   kubectl -n <ns> get mkart <artifact-name> -o jsonpath='{.spec.compatibility.kernelKeys}{"\n"}'
   ```

2. Stream all winning kernel sources in human-readable plain text (`format=text`, the default):

   ```bash
   kubectl get --raw \
     "/apis/worker.gpustack.ai/v1/namespaces/<ns>/modelkernelartifacts/<artifact-name>/source"
   ```

   Each kernel is preceded by `=== <localKernelKey> (sources/<slug>.<ext>) ===` in sorted
   `LocalKernelKey` order.

3. Filter the stream to a single kernel by URL-encoding every `/` in its `LocalKernelKey` as
   `%2F`:

   ```bash
   KEY_ENC="vllm%2F0.19%2Fnvidia%2Fsm_90a%2Frmsnorm%2F1111111111111111"
   kubectl get --raw \
     "/apis/worker.gpustack.ai/v1/namespaces/<ns>/modelkernelartifacts/<artifact-name>/source?format=text&kernelKey=${KEY_ENC}"
   ```

4. Download a deterministic `.tar.gz` audit archive containing only `dispatch-manifest.json`,
   `LICENSE`, and `sources/<slug>.<ext>` (add `&kernelKey=${KEY_ENC}` to export one kernel), then
   list or unpack it locally:

   ```bash
   kubectl get --raw \
     "/apis/worker.gpustack.ai/v1/namespaces/<ns>/modelkernelartifacts/<artifact-name>/source?format=tar.gz" \
     > kernel-sources.tar.gz
   tar -ztvf kernel-sources.tar.gz
   mkdir -p ./forged-sources && tar -zxf kernel-sources.tar.gz -C ./forged-sources
   ```

- **Dedicated RBAC**: `get` on `modelkernelartifacts` does not grant source downloads. Grant
  auditors explicit `get` permission on `modelkernelartifacts/source` in the tenant namespace:

  ```yaml
  apiVersion: rbac.authorization.k8s.io/v1
  kind: Role
  metadata:
    name: kernel-source-auditor
    namespace: team-a
  rules:
    - apiGroups:
        - worker.gpustack.ai
      resources:
        - modelkernelartifacts
      verbs:
        - get
        - list
    - apiGroups:
        - worker.gpustack.ai
      resources:
        - modelkernelartifacts/source
      verbs:
        - get
  ```

  Verify access with
  `kubectl auth can-i get modelkernelartifacts/source --subresource=source -n team-a --as=system:serviceaccount:team-a:<sa>`.
- **Post-mortem and legacy artifacts**: Quarantined artifacts (`status.quarantined: true`) stay
  readable through `/source` for post-mortem audit. Artifacts forged before embedded `sources/`
  existed fall back automatically to verified plain-text blobs inside the sibling
  `ModelDeploymentForgerStateArtifact` while still held in `NodeModelStore`.
- **No binaries exposed**: `/source` never reads or serves compiled `.cubin`/`.hsaco` binaries,
  host `.so` libraries, `solutions/`, `traces/`, or non-winning candidates. Artifacts backed by
  *`spec.source.image`* return HTTP `400` because kubelet mounts OCI images directly without
  caching them in `NodeModelStore`, and unresolved artifacts return HTTP `409`.

### Re-promoting artifacts

Re-promote an existing verified `ModelKernelArtifact` (for example, a `Soft`-quarantined
`CanarySLORegression` bundle, a `Shadow`-published artifact, or a `CanarySLOInconclusive` revert)
without re-running `ForgeSandbox` by setting *`spec.roles[].promoteArtifact`*:

```diff
 apiVersion: worker.gpustack.ai/v1
 kind: ModelDeploymentForger
 metadata:
   name: qwen-decode-forger
   namespace: team-a
 spec:
   mode: Active
   roles:
     - name: decode
+      promoteArtifact:
+        name: qwen-decode-forger-decode-gen-1
+        requestID: retry-after-baseline-fix-1  # optional; defaults to name
```

- **How `requestID` works**: *`requestID`* is an optional idempotency token (up to `64`
  non-whitespace characters) that defaults to *`name`* when omitted. The controller edge-triggers
  on the `(name, requestID)` pair against `status.roles[].lastPromoteRequest`.
- **No retry loops**: Once `status.roles[].lastPromoteRequest.state` reaches a terminal state
  (`Succeeded`, `RolledBack`, or `Rejected`), leaving *`promoteArtifact`* in `spec` does not
  re-trigger promotion, and unrelated edits (`probe`, `slo`, `suspend`) never re-run it. To retry
  the same artifact after a rollback, set a new *`requestID`*.
- **Preflight checks**: Re-promotion requires `mode: Active` and a verified `nodeStore` artifact
  owned by this forger. It checks `Resolved=True`, `Pinned=True`, ready `NodeModelStore` copies,
  non-`DevOnly` `verifiedExecutionMode`, compatibility, replica-agnostic kernel topology digest,
  and engine image digest, while always refusing `Hard`-quarantined artifacts.
- **Canary safety preserved**: Accepted requests persist `Promoting`, clear `Soft` quarantine,
  preserve `previousKernelArtifact`, skip `ForgeSandbox`, and run the full Canary readiness,
  dispatch-hit, and SLO gate without double-billing LLM usage.

### Day-2 actions

| Goal | Action | Effect |
|---|---|---|
| Stage rollout safety | Change *`spec.mode`* (`ObserveOnly`, `Shadow`, `Active`) | Switching to `ObserveOnly` aborts an active sandbox and skips state ingest. |
| Extract forged source | `kubectl get --raw .../modelkernelartifacts/<name>/source` | Streams plain-text source (`format=text`) or exports a `.tar.gz` bundle (`format=tar.gz`). |
| Re-promote verified artifact | Set *`spec.roles[].promoteArtifact`* (`name`, optional `requestID`) | Skips `ForgeSandbox`, clears `Soft` quarantine, and re-runs Canary promotion. |
| Retry same artifact | Change *`spec.roles[].promoteArtifact.requestID`* | Starts a fresh re-promotion attempt for the same artifact name. |
| Pause without deleting | Set *`spec.suspend`* to `true` | Releases target binding while preserving published artifacts. |
| Clear `RunnerMisconfigured` | Edit *`spec.sandbox.runner`* (`image`, `command`, `args`, `env`, `envFrom`) | Updates runner fingerprint and resumes launches. |
| Clear `BudgetExhausted` | Edit *`spec.sandbox`* (for example, raise budget env vars) | Updates sandbox fingerprint and resumes with cumulative usage. |
| Force re-forge | Change runner spec, knowledge-pack digest, or *`roles[].slo`* | Reopens previously covered kernel keys on the next pass. |
| Revert to stock kernels | Set *`spec.suspend`* to `true` (or delete `mdf`) and clear *`roles[*].kernelArtifactRef`* | Recreates replicas slot by slot back to stock engine kernels. |

### Upgrade and downgrade

Upgrading to an operator release with `ModelDeploymentForger` causes no rollout churn for existing
`ModelDeployment`s that omit *`spec.roles[*].kernelArtifactRef`* and have no `forger-binding`
annotation. To disable `stage-engine-plugin` staging cluster-wide without unbinding forgers, set
the `forger-enable-engine-plugin` `Setting` (`GPUSTACK_FORGER_ENABLE_ENGINE_PLUGIN`) to `false`.

Before downgrading to a release without `ModelDeploymentForger`, run these steps in order:

1. Delete all `ModelDeploymentForger` resources in every namespace and verify all
   `ModelDeploymentForgerStateArtifact` objects are removed.
2. Clear *`spec.roles[*].kernelArtifactRef`* on any `ModelDeployment` using forged kernels and wait
   for replicas to return to stock kernels.
3. Delete all `ModelKernelArtifact` resources so `NodeModelStore` releases pinned kernel digests.
4. Clear *`spec.registryExport`* on `ModelStore` objects and clear
   `modelManager.registryExport.secretNames` in Helm values if configured.

## Limitations

`ModelDeploymentForger` targets single-GPU operators on `vLLM` and `SGLang` roles of kind `Server`,
`Prefill`, or `Decode`:

| Category | Status | Scope |
|---|---|---|
| Unconditional operators | Supported | `rmsnorm`, `layernorm`, `rope_kv_append`, `activation_quant`, `moe_router_topk`, `moe_permute_unpermute`, `paged_attention`, `ragged_prefill_attention`, `mla_local`, `speculative_verify`, `sampling_logits`, `custom_elementwise_fusion`, `moe_grouped_gemm` |
| Plugin capture units | Supported | `custom_op` and `fx_subgraph` (`2`–`12` nodes) when a verified `ForgeEnginePlugin/v1` bundle is staged; host-sync calls remain excluded |
| Capability-gated GEMM | Supported | `fp8_block_scaled_gemm` on `nvidia/sm_90a`, `nvidia/sm_100a`, `amd/gfx942`, and `amd/gfx950` only |
| Dense and ungated GEMM | Excluded | `cublas*`, `hipblas*`, `rocblas*`, `aten::mm`, `deep_gemm*`, `mxfp8_gemm`, `nvfp4_gemm` |
| Multi-GPU collectives | Excluded | `nccl*`, `rccl*`, `hccl*`, `all_reduce`, `all_gather`, `reduce_scatter`, `all_to_all` |
| Unsupported role shapes | Rejected | *Encode*, CPU-only, unmanaged *`roles[].command`*, SGLang-Ray, and *Elastic EP* roles |

- **Version and shard scope**: Patch upgrades (`0.8.x`) reuse artifacts; minor upgrades
  (`0.8` → `0.9`) or *tensor parallelism (TP)* / *expert parallelism (EP)* edits re-forge.
- **Recreate capacity**: Each swap deletes the old slot first to avoid double GPU quota. A
  1-replica role has brief downtime.
- **SLO metric enforcement**: Local SLO checks enforce Goodput throughput, *TTFT*, *ITL*, and
  *`maxErrorRate`*. `PromptTokensPerSecond`, `TotalTokensPerSecond`, and
  *`targetPromptTokensPerSecond`* pass through to the runner only.
- **Image volume floor**: OCI image knowledge packs and *`spec.source.image`* kernel artifacts
  require Kubernetes `1.35+` and containerd `2.1+`.

## Troubleshooting

### Conditions

Separate transient holds (self-healing) from persistent holds (require a spec edit):

| Resource and condition | Healthy | Transient hold | Persistent hold |
|---|---|---|---|
| `mdf` `Bound` | `True` (`Bound`) | — | `False` (`TargetNotFound`, `AlreadyBound`, `TargetReplaced`, `InvalidBinding`) |
| `mdf` `Active` | `True` (`Active`) | `False` (`ShadowMode`, `ObserveOnlyMode`) | `False` (`Suspended`) |
| `mdf` `Blocked` | `False` (`NoBlock`) | `True` (`RolePaused`, `RuntimeControlUnsynced`, `RetirementInProgress`, `SandboxQuotaPending`, `KnowledgePackNotReady`, `EnginePluginRequired`) | `True` (`BudgetExhausted`, `UnverifiedRunnerPromotionBlocked`, `PinnedCapacityExceeded`, `PeerSyncDisabled`, `UnsupportedKnowledgePackSource`) |
| `mdf` `Ready` | `True` (`Idle`, `RollbackCompleted`) | `False` (`InProgress`) | `False` (`Degraded`) |
| `mdf` `RunnerMisconfigured` | `False` (or absent) | — | `True` (`RunnerMisconfigured` on runner exit `2`/`3`; edit `spec.sandbox.runner`) |
| `mkart` / `mdfsa` | `Resolved=True`, `Degraded=False`, `Pinned=True` | `Resolved=False` (`Resolving`) | `Resolved=False` (`SourceLost`, `DigestMismatch`), `Pinned=False` (`PinnedCapacityExceeded`), `mkart` `status.quarantined: true` |

### Common issues

| Symptom | Signal | Resolution |
|---|---|---|
| Probing or promotion paused | `Blocked=True` (`RolePaused`, `RuntimeControlUnsynced`, `RetirementInProgress`) | Unpause the role, wait for `runtimeControl` sync, or wait for retirement to finish. |
| Probe blocked on missing plugin | `Blocked=True` (`EnginePluginRequired`) | In `ObserveOnly` or `Shadow`, switch to `Active` (or stage `ForgeEnginePlugin/v1`) because non-mutating modes do not inject `stage-engine-plugin`; in `Active`, wait for serving `Pod`s to roll out. |
| `ForgeSandbox` stuck pending | `Blocked=True` (`SandboxQuotaPending`) | Free `1` accelerator unit in the target `ClusterQueue` or raise *`sandbox.priorityClassName`*. |
| Multi-node rollout blocked | `KernelsReady=False` (`PeerSyncDisabled`) | Enable `model-store-peer-sync` and set `modelManager.port: 32445` on consumer `Node`s. |
| Previous state not mounted | Generation message `[previousState=Unavailable ...]` | Check `mdfsa` node readiness across candidate `Node`s or enable `model-store-peer-sync`. |
| Registry push failing | `NodeModelStore` `status.registryExports[]` `state: Failed` | Check the entry `reason`; for `AccessDenied`, add the `Secret` to `modelManager.registryExport.secretNames`. |
| No new sandbox launches | `RunnerMisconfigured=True` | Edit *`spec.sandbox.runner`* (`image`, `command`, `args`, `env`, `envFrom`) to change the runner fingerprint. |
| Forging paused on budget | `Blocked=True` (`BudgetExhausted`) | Update *`spec.sandbox`* (for example, raise budget env vars) to clear the hold. |
| Pin ceiling reached | `Blocked=True` (`PinnedCapacityExceeded`) | Delete unused `ModelPrefetch` pins or lower *`rollout.maxRetainedGenerations`*. |
| Knowledge pack blocked | `Blocked=True` (`KnowledgePackNotReady`, `UnsupportedKnowledgePackSource`) | Wait for the hub `ModelArtifact` cache or switch to `artifactRef` below Kubernetes `1.35` / containerd `2.1`. |
| Promotion refused | `Blocked=True` (`UnverifiedRunnerPromotionBlocked`) | Set *`sandbox.runner.executionMode`* to `BrokeredIsolatedWorker` or `BrokeredTemplateParameterized`. |
| Canary rolled back | `Ready=True` (`RollbackCompleted`), `mkart` `status.quarantined: true` | Inspect `status.quarantineSeverity` (`kubectl get mkart -o wide`). For `Soft` (`CanarySLORegression` or crash-free `RolloutTimeout`), set *`spec.roles[].promoteArtifact`* to re-run Canary without re-forging; for `Hard` faults, fix the root cause and re-forge. |
| Re-promote rejected | `status.roles[].lastPromoteRequest.state: Rejected` | Check `lastPromoteRequest.reason` (`HardQuarantined`, `ModeNotActive`, `ArtifactNotFound`, `ArtifactNotResolved`, `UnsupportedSource`, `TargetDeploymentMismatch`, `UnverifiedRunnerPromotionBlocked`, `SourceLost`, `PeerSyncDisabled`, `CompatibilityMismatch`, `TopologyMismatch`, `EngineImageDigestMismatch`, `PinTimeout`, `PreflightTimeout`, `PromotionRejected`) and `RepromotionRejected` Events. |
| Reopen skipped | Generation `Skipped` (`SLOGapUnreachableByKernel`, `ReopenBudgetExhausted`) | Scale replicas or parallelism when kernel share cannot close the gap, or wait for *`reopenWindowSeconds`*. |
| SLO still below after promotion | `activeKernelArtifact` bound with positive `device_aot` dispatch hits, `gpustack_forger_slo_met` at `0` with sustained `gpustack_forger_slo_deficit_windows` | Kernel share hit its Amdahl ceiling or prefill bursts inflate *ITL* `p95`; keep the active bundle and scale replicas (`ModelDeploymentScaler`), disaggregate Prefill/Decode, or recalibrate *`spec.roles[].slo`*. |

---

**See also** — [Model Deployment Configuration](/gpustack-operator/v0.14.0-rc2/docs/modules/model-deployment/configuration/index.md) (role fields, rollout behavior, and admission rules) · [Model Deployment Scaling](/gpustack-operator/v0.14.0-rc2/docs/modules/model-deployment/scaling/index.md) (`ModelDeploymentScaler` coexistence) · [Online Runtime Control](/gpustack-operator/v0.14.0-rc2/docs/modules/model-deployment/runtime-control/index.md) (live parameter tuning and role pause) · [Model Store Operations](/gpustack-operator/v0.14.0-rc2/docs/modules/model-delivery/operations/index.md) (`NodeModelStore` cache and watermark collection) · [Observability](/gpustack-operator/v0.14.0-rc2/docs/operate/observability/index.md) (Grafana dashboards and Prometheus setup)

**Next** → [Online Runtime Control](/gpustack-operator/v0.14.0-rc2/docs/modules/model-deployment/runtime-control/index.md) — tune serving parameters and pause roles live.
