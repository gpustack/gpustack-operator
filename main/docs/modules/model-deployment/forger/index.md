# Model Deployment Forger

A `ModelDeploymentForger` (`mdf`) automates closed-loop single-GPU kernel specialization for a
running `ModelDeployment`. It runs 3–5 step sentinel probes, builds and verifies candidate kernels
in a Kueue-admitted `ForgeSandbox` `Pod`, stores verified bundles in `NodeModelStore` as
`ModelKernelArtifact` (`mkart`) objects, and rolls them out with readiness-gated canary checks.

It can also publish the runner's campaign state as a `ModelDeploymentForgerStateArtifact`
(`mdfsa`) and replicate published outputs to an OCI registry.

![Model deployment forging workflow](/gpustack-operator/main/docs/assets/diagrams/model-deployment-forger.svg)

## Contents

- [Workflow and modes](#workflow-and-modes)
- [Scope and exclusions](#scope-and-exclusions)
- [Runner and verifier contract](#runner-and-verifier-contract)
- [Sandbox outputs and exports](#sandbox-outputs-and-exports)
- [Runtime coexistence](#runtime-coexistence)
- [Canary rollout and rollback](#canary-rollout-and-rollback)
- [Upgrade and downgrade](#upgrade-and-downgrade)
- [Troubleshooting](#troubleshooting)

## Workflow and modes

Each `ModelDeploymentForger` targets one `ModelDeployment` in the same namespace and drives a
six-phase loop per role: `Idle` → `Probing` → `Forging` → `Verifying` → `Publishing` → `Promoting`.
Select the autonomy level with *`spec.mode`*:

| Mode | Probe | `ForgeSandbox` and `mkart` | Target `ModelDeployment` |
|---|---|---|---|
| `ObserveOnly` | Runs 3–5 step probe | Skipped | Unchanged |
| `Shadow` (default) | Runs 3–5 step probe | Builds, verifies, and pins | Unchanged |
| `Active` | Runs 3–5 step probe | Builds, verifies, and pins | Promotes *`kernelArtifactRef`* |

*`spec.mode`* and *`spec.sandbox.runnerMode`* are two independent settings:

- ***`spec.mode`*** (`ObserveOnly`, `Shadow`, `Active`) controls how far the closed loop goes —
  from probing only, to forging and publishing artifacts without touching serving pods, to
  canary-promoting verified kernels onto the target `ModelDeployment`.
- ***`spec.sandbox.runnerMode`*** (`External` or `Mock`) applies only when a `ForgeSandbox` runs
  (in `Shadow` or `Active` mode). `External` (default) runs your own pluggable runner container
  configured in *`spec.sandbox.runner`*; `Mock` runs the operator's built-in Go mock helper for
  cluster integration tests without a Python or LLM runner.

The runner in the example below is a placeholder. No runner release exists yet, so the image, the
command, and the settings names stand for whatever an external runner ships; substitute your own.
The contract the operator relies on is narrow: the exit codes, the injected variables, and the
directories in [Runner and verifier contract](#runner-and-verifier-contract).

Start in `ObserveOnly` or `Shadow` to confirm bottleneck detection and sandbox verification before
switching to `Active`:

```yaml
apiVersion: worker.gpustack.ai/v1
kind: ModelDeploymentForger
metadata:
  name: qwen-decode-forger
  namespace: team-a
spec:
  targetRef:
    name: qwen-pd  # immutable; ModelDeployment in this namespace
  mode: Active   # ObserveOnly | Shadow | Active (default: Shadow)
  suspend: false
  roles:
    - name: decode  # target role: Server, Prefill, or Decode
      maxKernelsPerGeneration: 4  # 1..16; top non-GEMM bottlenecks
      minSpeedupRatio: "1.05"     # >= 1.01 required by forge-verifier
      slo:
        scope: Role
        windowSeconds: 60
        metric: Goodput
        targetGenerationTokensPerSecond: "120"
        ttftTargetMilliseconds: "500"
        itlTargetMilliseconds: "40"
  probe:
    steps: 4              # 3..5 steps (default: 4)
    cooldownSeconds: 600  # minimum 60 s between passes
    minActiveRequests: 1  # default 1; set explicitly to 0 to probe idle replicas
  sandbox:
    runnerMode: External  # External | Mock (default: External)
    runner:
      image: registry.example.com/forge-runner:v0  # placeholder: no runner release exists yet
      imagePullPolicy: IfNotPresent
      executionMode: BrokeredIsolatedWorker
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
    priorityClassName: forge-batch
    activeDeadlineSeconds: 1800  # 60..14400 (default: 1800)
    outputSizeLimit: 2Gi         # 64Mi..16Gi (default: 2Gi)
    imagePullSecrets:
      - name: runner-regcred
    resources:
      cpu: "8"
      ram: 32Gi
      localStorage: 20Gi
  rollout:
    maxRetainedGenerations: 3   # 1..16; prunes older unreferenced mkart
    failureTimeoutSeconds: 600  # auto-rollback deadline on canary failure
    sloGate:
      enabled: true
      observationWindowSeconds: 120
      minSamples: 32
      maxGoodputRegressionPercent: "3"
      requireKernelDispatchHits: true
      maxInconclusiveWindows: 2
      maxReopenAttempts: 3
      reopenWindowSeconds: 86400
```

Set *`spec.suspend`* to `true` to pause probing, sandbox creation, and promotion while releasing
the target binding without deleting the forger.

### Immutable kernel artifacts

In `Shadow` and `Active` modes, the worker creates an immutable `ModelKernelArtifact`
(`<forger>-<role>-gen-<N>`) backed by *`spec.source.nodeStore`*. Only the operator worker identity
can create `nodeStore` artifacts, and binary kernel bundles never use `ConfigMap`s or `Secret`s.

Tenants can also import pre-built kernel bundles into `ModelKernelArtifact` using a 40-character
hex commit SHA under *`spec.source.huggingFace`* or a digest-pinned *`spec.source.image`*
(`registry/repo@sha256:...`), then bind them via *`spec.roles[*].kernelArtifactRef`* when no
`ModelDeploymentForger` owns the target.

## Scope and exclusions

`ModelDeploymentForger` targets memory-bound and irregular single-GPU operators on `vLLM` and
`SGLang` roles running `Server`, `Prefill`, or `Decode` kinds.

| Category | Status | Details |
|---|---|---|
| Allowed single-GPU operators | Supported | `rmsnorm`, `layernorm`, `rope_kv_append`, `activation_quant`, `moe_router_topk`, `moe_permute_unpermute`, `paged_attention`, `ragged_prefill_attention`, `mla_local`, `speculative_verify`, `sampling_logits`, `custom_elementwise_fusion` |
| Dense and block-scaled GEMM | Excluded | `cublas*`/`hipblas*`/`rocblas*`, `aten::mm`, `fp8_blockwise_gemm`, `mxfp8_gemm`, `nvfp4_gemm`, `deep_gemm*` |
| Multi-GPU collectives | Excluded | `nccl*`/`rccl*`/`hccl*`, `all_reduce`, `all_gather`, `reduce_scatter`, `all_to_all`, `fused_all_reduce*` |
| Unsupported role shapes | Rejected | *Encode* roles, CPU-only roles, unmanaged *`roles[].command`* roles, SGLang-Ray roles, and *Elastic EP* roles |

Each target key encodes static per-rank shard dimensions after *tensor parallelism (TP)* and
*expert parallelism (EP)* sharding and normalizes the engine version to `major.minor` (keeping
pre-release tags separate), excluding dynamic batch or sequence lengths. Patch upgrades (`0.8.x`)
reuse verified artifacts, while minor upgrades (`0.8` → `0.9`) or *TP*/*EP* changes trigger
re-forging.

## Runner and verifier contract

In `sandbox.runnerMode: External`, the operator launches a PSA `baseline`-hardened, Kueue-admitted
`ForgeSandbox` `Pod` (`Privileged: false`, `ReadOnlyRootFilesystem: true`,
`AllowPrivilegeEscalation: false`, `Capabilities.Drop: ["ALL"]`, `SeccompProfile: RuntimeDefault`)
pinned to the role's GPU architecture.

No `RunAsUser` or `RunAsNonRoot` is forced, so each container uses its image default `USER`. The
`Pod` is bounded by *`sandbox.activeDeadlineSeconds`* (`60`–`14400`, default `1800`) and
*`sandbox.outputSizeLimit`* (`64Mi`–`16Gi`, default `2Gi`).

Four stages run inside the `Pod` in `External` mode (three in `Mock` mode):

1. **`initContainer: forge-runner`**: Reads `forge-request.json`, `definitions/*.json`, and
   `workloads/*.jsonl` from `/var/run/gpustack/forge/input/` and writes `dispatch-manifest.json`,
   `solutions/*.json`, `kernels/*`, and `traces/*.json` into the `forge-output` `emptyDir`.
2. **`initContainer: forge-stage-sentinel`** (`External` mode only): Copies the operator's built-in
   `gpustack-engine-sentinel` package into a read-only `forge-sentinel` `emptyDir` for the verifier.
3. **`initContainer: forge-verifier`**: Mounts `forge-output` read-only, validates file integrity and
   checksums, re-executes candidate kernels on the sandbox GPU against held-out workloads, enforces
   *`minSpeedupRatio`* and numerical tolerances, and writes `verification-report.json`.
4. **`forge-hold` main container**: Runs `gpustack-operator model-forger hold` to keep the `Pod` in
   `Running` after all init containers exit `0` so the seed `Node`'s `model-manager` can ingest
   `forge-output` directly from kubelet's `emptyDir`.

### Pod assumptions

The runner must work within these `ForgeSandbox` assumptions:

- **PSA `baseline` hardened security context**: containers run with `Privileged: false`,
  `ReadOnlyRootFilesystem: true`, `AllowPrivilegeEscalation: false`, `Capabilities.Drop: ["ALL"]`,
  `SeccompProfile: RuntimeDefault`, and a bounded writable `/tmp` `emptyDir` (`2Gi`). The operator
  intentionally omits `RunAsUser`, `RunAsNonRoot`, and `FSGroup` so stock engine verifier images
  and GPU/ROCm runner toolchains run under their image's default `USER` (commonly UID `0`).
- **No Docker**: no container runtime is available inside the `Pod`; the runner never builds or
  runs nested containers.
- **Confined sandbox network (opt-in)**: when the cluster administrator configures the
  `network-isolation-pod-cidrs` `Setting` (`worker.networkIsolationPodCIDRs` in Helm values),
  `NetworkIsolationReconciler` reconciles `gpustack-forger-sandbox-isolation` in every non-reserved
  namespace — permitting ingress only from the operator namespace to TCP `9095` (`metrics`), and
  egress to operator-namespace broker ports (`8080`, `443`, `8443`), external `0.0.0.0/0` excluding
  the configured pod CIDRs, and port-scoped DNS (`53/UDP`, `53/TCP`).

### Runner exit codes

The runner reports its outcome through its exit code:

| Exit code | Meaning |
|---|---|
| `0` | At least one kernel emitted, and every emitted entry passed the runner's own check |
| `1` | No kernel passed |
| `2` | Invalid input |
| `3` | Vendor mismatch |

Before any non-zero exit, the runner writes a one-line reason to `/dev/termination-log`; the
operator carries that reason into the generation status. On the operator side:

- Any non-zero exit whose termination message begins with `BUDGET_EXHAUSTED` records the generation
  as `Skipped` (`Reason: BudgetExhausted`), sets `Blocked=True` (`Reason: BudgetExhausted`), and
  pauses further sandbox creation until *`spec.sandbox`* changes.
- Exit `1` (without `BUDGET_EXHAUSTED`) records the generation as `Skipped` (`RunnerNoKernel`) and
  waits for the probe cooldown.
- Exit `2` or `3` records `RunnerFailed`, sets the `RunnerMisconfigured` condition to `True`, and
  pauses every sandbox launch until the runner fingerprint changes (`RunnerReconfigured`).

### Runner container isolation

Configure your external runner image and container overrides under *`spec.sandbox.runner`*
(`image`, `imagePullPolicy`, `command`, `args`, `env`, and `envFrom`) when *`spec.sandbox.runnerMode`*
is `External` and *`spec.mode`* launches sandboxes (`Shadow` or `Active`). In `spec.mode: ObserveOnly`,
*`sandbox.runner`* is optional because no sandbox launches; in `spec.sandbox.runnerMode: Mock`,
*`sandbox.runner`* must be omitted:

- **Strict container boundary**: *`sandbox.runner`* (`command`, `args`, `env`, `envFrom`, and
  `imagePullPolicy`) applies strictly to `initContainer: forge-runner` and is never exposed to
  `forge-stage-sentinel`, `forge-verifier`, or `forge-hold`.
- **Reserved operator prefix**: `GPUSTACK_FORGE_*` environment names and `envFrom` prefixes are
  reserved and rejected. Operator-injected `GPUSTACK_FORGE_INPUT_DIR`, `GPUSTACK_FORGE_OUTPUT_DIR`,
  `GPUSTACK_FORGE_STATE_DIR`, `GPUSTACK_FORGE_PREVIOUS_STATE_DIR`, `GPUSTACK_FORGE_ENGINE_IMAGE`,
  and `GPUSTACK_FORGE_KB_DIR` are always set on `forge-runner` (empty when unmounted or unset) and
  always override `envFrom`.
- **Execution mode gating**: *`sandbox.runner.executionMode`* declares `BrokeredIsolatedWorker`
  (default), `BrokeredTemplateParameterized`, or `DevOnly`. The operator derives promotion
  eligibility from admission policy and the realized sandbox `Pod` spec, blocking `Active`
  promotion on `DevOnly` or `Unverified` sandboxes (`UnverifiedRunnerPromotionBlocked`) regardless
  of any runner output claims.
- **Runner fingerprint**: any change to *`sandbox.runner`* (`image`, `executionMode`, `command`,
  `args`, `env` names or values, `envFrom`) or resolved *`sandbox.knowledgePacks[]`* digests changes
  the runner fingerprint and reopens every kernel key the previous runner covered. Editing a
  referenced `Secret` or `ConfigMap` does not change the fingerprint.
- **One parameter entry**: the operator's own parameters reach the runner only through the
  operator-injected *`GPUSTACK_FORGE_*`* variables and the input directory. Everything else a runner
  needs (its model, provider token, provider URL) is the runner's own configuration, supplied through
  *`sandbox.runner.env`* or *`envFrom`*; the operator never reads it, and it counts toward the
  fingerprint.
- **Registry credentials and allowlists**: *`sandbox.imagePullSecrets`* merges after the target
  role's *`imagePullSecrets`* (deduplicated in order), and `forger-allowed-runner-image-prefixes`
  restricts allowed *`sandbox.runner.image`* prefixes.
- **Deterministic mock mode**: Set *`sandbox.runnerMode`* to `Mock` (with *`sandbox.runner`* omitted)
  to run the built-in Go `gpustack-operator model-forger mock` and `model-forger verify` helpers
  without Python.

### Knowledge pack mounts

Mount up to 16 read-only knowledge packs into `forge-runner` at `/var/run/gpustack/forge/kb/<name>`
under *`sandbox.knowledgePacks[]`* (setting `GPUSTACK_FORGE_KB_DIR` to `/var/run/gpustack/forge/kb`):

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

- **`source.artifactRef`**: references a same-namespace resolved hub `ModelArtifact` (`HuggingFace`
  or `ModelScope` only) mounted read-only via `model.csi.gpustack.ai`. Non-hub `ModelArtifact`s are
  rejected, and unresolved or unready node caches hold sandbox launch with `KnowledgePackNotReady`.
- **`source.image`**: mounts a digest-pinned OCI image (`repo@sha256:<64hex>`) via a Kubernetes
  `ImageVolume`. Requires Kubernetes 1.35+ and containerd 2.1+ on candidate pool `Node`s
  (`UnsupportedKnowledgePackSource` otherwise) and obeys `forger-allowed-knowledge-pack-image-prefixes`.
- **Runner-only scope**: knowledge packs mount strictly on `initContainer: forge-runner` and are
  never mounted on `forge-stage-sentinel`, `forge-verifier`, or `forge-hold`.

### Sandbox network egress

Cross-namespace `ForgeSandbox` network isolation is opt-in through the cluster-wide
`network-isolation-pod-cidrs` `Setting` (`worker.networkIsolationPodCIDRs` in Helm values), shared
with `Instance` isolation. When blank (default), no policy is rendered; when set,
`NetworkIsolationReconciler` reconciles `gpustack-forger-sandbox-isolation` in every non-reserved
namespace:

- **Ingress**: allows TCP port `9095` (`metrics`) only from the operator namespace (default
  `gpustack-system`) so the `metrics` subresource can scrape live sandbox progress.
- **Egress**: allows in-cluster broker ports (`8080`, `443`, `8443`) to the operator namespace,
  external `0.0.0.0/0` excluding the configured CIDRs (no port cap so private LLM gateways on custom
  ports remain reachable), and port-scoped DNS (`53/UDP`, `53/TCP`). Pod CIDRs alone do not cover
  node IPs, Kubernetes service CIDRs, or cloud metadata (`169.254.169.254/32`); include any ranges
  you want blocked in `network-isolation-pod-cidrs` or layer a stricter companion policy.

For stricter clusters, add a companion egress `NetworkPolicy` targeting
`app.kubernetes.io/component: forge-sandbox` that restricts external egress to an explicit proxy
or gateway (or a CNI FQDN rule such as Cilium `toFQDNs`):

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

### Sandbox accelerator allocation

Both `forge-runner` and `forge-verifier` run as sequential `initContainer`s, so the `ForgeSandbox`
`Pod` consumes one accelerator unit plus optional host *`cpu`*, *`ram`*, and *`localStorage`*:

| Allocation mode | *`sandbox.resources`* fields | Guidance |
|---|---|---|
| `Exclusive` (default) | Omit slicing and partitioning fields | Requests `1` whole card; recommended for deterministic verification timing. |
| `Partitioned` | Set *`acceleratorPartitionedProfile`* (e.g., `"3g.40gb"`) | Requests `1` hardware partition on a partition-offering pool; mutually exclusive with slicing. |
| `Sliced` | Set *`acceleratorSlicedMemoryPercentage`* (`1`–`100`) and optional *`acceleratorSlicedCoresPercentage`* (`0`–`100`) | Requests `1` software slice on a logically sliceable pool; subject to neighbor contention. |

## Sandbox outputs and exports

A `ModelDeploymentForger` coordinates ephemeral per-run objects (`ConfigMap`, `ForgeSandbox` `Pod`)
and durable content-addressed artifacts in `NodeModelStore` (`ModelKernelArtifact` and optional
`ModelDeploymentForgerStateArtifact`, plus optional async OCI registry exports). Neither opt-in
feature changes the kernel path: an artifact keeps its `nodeStore` source, and a failed export
never fails a generation.

![ModelDeploymentForger generated resources and consumption](/gpustack-operator/main/docs/assets/diagrams/model-deployment-forger-resources.svg)

### Campaign state output

Enable the state output per forger under *`sandbox.stateOutput`*:

```diff
 apiVersion: worker.gpustack.ai/v1
 kind: ModelDeploymentForger
 metadata:
   name: qwen-decode-forger
   namespace: team-a
 spec:
   sandbox:
+    stateOutput:
+      enabled: true     # adds the forge-state volume and the injected variable
+      sizeLimit: 256Mi  # 64Mi..1Gi; default 256Mi
```

- Both `GPUSTACK_FORGE_STATE_DIR` and `GPUSTACK_FORGE_PREVIOUS_STATE_DIR` are always injected on
  `forge-runner` with an empty value when disabled or unmounted, shadowing any `envFrom` key of the
  same name.
- *`sandbox.runner.command`* is required when *`stateOutput.enabled`* is `true` in `External` mode
  so the sandbox step wrapper preserves state across non-zero runner exits.
- Only the runner container mounts `forge-state` (writable) and `forge-previous-state` (read-only);
  the verifier, stage, and hold containers never mount them.

When enabled, the sandbox gains the `forge-state` `emptyDir` at `/var/run/gpustack/forge/state`
and sets `GPUSTACK_FORGE_STATE_DIR` to that path. The runner writes regular single-link files
(symlinks are refused) and lists them in `snapshot-manifest.json` (`MaxFiles = 1024`; pack
multi-file campaign snapshots into one deterministic archive):

| Field | Value |
|---|---|
| `schemaVersion` | `gpustack-forge-snapshot/v1` |
| `entries[].path` | Member path, relative to the state directory |
| `entries[].size` | Member size in bytes |
| `entries[].digest` | `sha256:` plus 64 lowercase hex characters |

The manifest lists every other member exactly once and never itself. An empty `entries` list is a
valid cold state. The feature is inert until the runner writes a state output: enable
*`stateOutput`* only for runners that produce one.

### State ingestion and mounts

The worker ingests the state tree as soon as the runner container terminates, before
verification runs and whatever the kernel verdict will be. The ingest is idempotent by digest, so
a worker restart re-ingests the same tree without a second artifact.

The ingest publishes a `ModelDeploymentForgerStateArtifact` (`mdfsa`), a sibling of
`ModelKernelArtifact`:

- Only the operator worker identity creates one, its whole `spec` is immutable, and
  *`spec.source.nodeStore`* is its only source.
- It carries the owning forger (`forgerRef`), the role, the generation, and the engine and
  hardware compatibility copied from the forge request. It carries no kernel keys, and a
  `ModelDeployment` cannot bind it as *`roles[].kernelArtifactRef`*.
- The forger records `status.roles[].forgeStateRef` (name, digest, generation) at ingest time.
  This reference is the durable record of the published state.
- Only the artifact that `forgeStateRef` names is pinned on its seed node, counted against the
  node's pin ceiling. A generation's state artifact is pruned with that generation's kernel
  artifact unless referenced.
- The node plugin reads these artifacts: its `ClusterRole` carries `get`, `list`, and `watch` on
  `ModelDeploymentForgerStateArtifact`s.
- At ingest time, the worker records an immutable `worker.gpustack.ai/forger-state-attestation`
  annotation (`manifestDigest`, `producerPodUID`, `verifiedExecutionMode`, `sloFingerprint`,
  `topologyDigest`, `activePackSetDigests`, `engineImageDigest`) on the `mdfsa` and injects it into
  the next `forge-request.json` as `previousStateAttestation` alongside `topology`, `slo`,
  `trafficSnapshot`, and `engineImage`.

Generation messages carry at most one `previousState` clause and at most one `forgeState` clause:

| Clause | Meaning |
|---|---|
| `[previousState=ColdStart]` | A generation with *`sandbox.stateOutput`* enabled has no previous state to mount |
| `[previousState=Unavailable reason=<r>]` | The next sandbox could not mount the previous state |
| `[forgeState=ForgeStatePublished artifact=<name>]` | The state tree was ingested and published |
| `[forgeState=ForgeStateSkipped reason=<r>]` | No ingest was attempted, or it was refused; a timeout reads `reason=IngestTimeout last=<r>` with the last error |

The clause is part of the generation message only; `forgeStateRef` survives it. A forger that
never enables *`sandbox.stateOutput`* gets no `previousState` clause: the campaign state stays
inert until the runner writes a state output.

The next sandbox mounts the referenced artifact read-only at `/var/run/gpustack/forge/previous-state`
through `model.csi.gpustack.ai` and sets `GPUSTACK_FORGE_PREVIOUS_STATE_DIR` to that path only
when every `Node` the sandbox may land on reports the digest `Ready` in `NodeModelStore` or enables
Peer Sync. Otherwise the mount stays absent (`GPUSTACK_FORGE_PREVIOUS_STATE_DIR` stays empty) and
the generation message carries `[previousState=Unavailable ...]`. A cold start is a valid state.

### Registry export opt-in

Add *`sandbox.registryExport`* to opt a forger's published outputs into replication:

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

- Omitting the field means no export; there is no default profile.
- Admission checks only the profile id's syntax. The name resolves at publishing time, and a
  profile that no longer exists skips the export: the generation message carries
  `[registryExport=RegistryExportUnavailable profile=vendor-registry]` while the generation
  succeeds.

The push follows `https` redirects (at most five), never to `http`, and sends the credential only
to the configured registry host and any host listed in *`allowedAuthHosts`*. Registries that
offload uploads to object storage work through pre-signed URLs without receiving credentials.

Declare export profiles on a cluster-scoped `ModelStore` (`worker.gpustack.ai/v1`) under
*`spec.registryExport.profiles[]`* (at most 8 profiles, unique ids). `NodeModelStoreReconciler`
automatically renders matching profiles onto every matched `Node`'s `NodeModelStore`
`spec.registryExport`, including newly scaled `Node`s. See [Model Store
Operations](/gpustack-operator/main/docs/modules/model-delivery/operations/index.md#modelstore-overrides) for selector ownership:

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
        allowedAuthHosts:   # optional; extra HTTPS hosts for separate Bearer token realms
          - auth.example.com
```

| Field | Rules |
|---|---|
| `id` | DNS label; the forger's *`registryExport.profile`* names it |
| `endpoint` | Plain `https` host; no path, userinfo, query, or other scheme |
| `repositoryPrefix` | Placeholders `{namespace}`, `{forger}`, `{role}`, `{generation}` only |
| `credentialSecretRef` | `name` and `key` of a `Secret` in the operator's namespace |
| `caBundleConfigMap` | Optional `ConfigMap` key holding PEM certificates trusted beside the system pool |
| `allowedAuthHosts` | Optional list (at most 8) of plain `https` `host[:port]` entries for Bearer auth |

The endpoint's TLS verification is never skipped: omit *`caBundleConfigMap`* to trust only the
system root CA pool, or supply it to trust additional PEM certificates.

The push credential is the `Secret` key's value as `username:password`. By default, `model-manager`
receives zero `Secret` `get` permissions so control-plane `Secret`s stay unreachable from nodes.
Administrators opt in by listing push-credential `Secret` names in `modelManager.registryExport.secretNames`,
enforced via RBAC `resourceNames` in the operator namespace.

No credential crosses the ingest channel or appears in logs. The push uses the store's proxy
settings (`model-artifact-https-proxy` and `model-artifact-no-proxy`).

The export is asynchronous: the plugin queues the push and answers the ingest request
immediately. A failed push never fails a generation.

### Export images and status

Each export pushes one OCI 1.1 image to the resolved repository:

- One layer: the published tree as a gzip-compressed `tar`.
- A minimal image config.
- Manifest annotations: `ai.gpustack.manifest.digest`, `ai.gpustack.manifest.kind`,
  `ai.gpustack.namespace`, `ai.gpustack.forger`, `ai.gpustack.role`, `ai.gpustack.generation`, and
  `org.opencontainers.image.created`.
- The image is tagged with the tree's digest hex, and an attempt whose outcome is unknown asks
  the registry for the manifest by digest before it retries.

`NodeModelStore.status.registryExports[]` records the outcome, one entry per digest per
repository (at most 256):

| Field | Value |
|---|---|
| `digest` | The tree's manifest digest |
| `kind` | `Kernel` or `ForgeState` |
| `profile` | Export profile id that produced this entry |
| `repository` | The resolved repository name |
| `state` | `Pending`, `Pushed`, or `Failed` |
| `reason` | On `Failed`: `InvalidRequest`, `AccessDenied`, `RegistryUnavailable`, `RegistryExportUnavailable`, or `SourceUnavailable` (the tree no longer exists on the node) |
| `pushedAt` | When the registry first held the digest |

The forger and the kernel artifact write nothing about an export; the `reason` names no tenant
and no credential, and the full error is in the plugin's log.

A registry is never needed to publish or distribute a forged kernel. The seed node's
`NodeModelStore` holds the verified tree, Peer Sync serves it to the other nodes over the plugin's
peer port, and the CSI volume mounts it into every replica; that is the delivery path on any
supported Kubernetes version. The export only adds a replica beside it.

To consume a registry-backed copy, create a new `ModelKernelArtifact` with *`spec.source.image`*.
Resolve the exported image's tag to its OCI digest (the tag names the tree's digest hex) and
pin that digest in the reference (`registry/repository@sha256:...`).

The image source mounts through a Kubernetes image volume, which needs Kubernetes 1.35 or later
(apiserver and kubelet) and containerd 2.1 or later. Never re-point the original artifact: it
keeps its `nodeStore` source.

### Usage and live metrics

`ModelDeploymentForger` exposes two-layer token, cost, and wall-time billing alongside live
sandbox scraping without expanding `spec`:

- **Latest-only role history (`maxItems=1`)**: `status.roles[].generations` retains only the most
  recent entry (`generations[0]`). `generations[0].usage` carries per-generation budgets, token
  counts, `modelCalls`, `costMicrousd`, phase durations (`wallTimeMs`, `llmDurationMs`,
  `evalDurationMs`, `decisionDurationMs`), `completeness`, and `byModel[]`.
- **Cumulative totals and passthrough**: `status.usage` idempotently accumulates token, call, cost,
  and duration totals across completed generations. When non-nil, subsequent sandboxes receive
  `cumulativeUsage` in `forge-request.json` so runners can enforce cumulative caps and exit with
  `BUDGET_EXHAUSTED` (`Blocked=True` until *`spec.sandbox`* changes).
- **Real-time `metrics` subresource**: Query
  `GET /apis/worker.gpustack.ai/v1/namespaces/<ns>/modeldeploymentforgers/<name>/metrics` to combine
  persisted `status.usage` and latest generation status with live progress scraped from active
  `ForgeSandbox` `Pod`s on TCP port `9095`.
- **Worker Prometheus metrics**: `gpustack_forger_probes_total`,
  `gpustack_forger_probe_duration_seconds`, `gpustack_forger_sandbox_runs_total`,
  `gpustack_forger_promotions_total`, `gpustack_forger_rollbacks_total`,
  `gpustack_forger_kernel_dispatch_hits_total`, `gpustack_forger_kernel_compile_bypasses_total`,
  `gpustack_forger_canary_slo_verdicts_total`, `gpustack_forger_llm_tokens_total`,
  `gpustack_forger_llm_cost_microusd_total`, and `gpustack_forger_wall_time_seconds_total`.

## Runtime coexistence

`ModelDeploymentForger` and `ModelDeploymentScaler` can bind the same `ModelDeployment`
simultaneously without conflict:

- **Orthogonal bindings**: `forger-binding` fences *`spec.roles[*].kernelArtifactRef`*, while
  `scaler-binding` fences *`spec.roles[*].replicas`*.
- **Runtime control alignment**: The forger holds probing and promotion whenever a target role has
  *`pause: true`*, unsynced *`runtimeControl`*, or an active replica retirement (`status.retirement`).
- **Node cache pinning**: Active and rollback-protected `ModelKernelArtifact` digests stay pinned in
  `NodeModelStore.spec.pinned` so watermark collection never evicts them before promotion converges.
- **Scale-down hold window**: During `Probing` and `Promoting`, the forger maintains a TTL-bounded
  `modeldeployment.gpustack.ai/forger-window` annotation on the target `ModelDeployment`.
  `ModelDeploymentScaler` holds voluntary scale-downs while the window is active, never blocks
  emergency scale-ups, and cleans up expired annotations automatically.

## Canary rollout and rollback

When `Active` mode promotes a new `ModelKernelArtifact` onto *`spec.roles[*].kernelArtifactRef`*,
`ModelDeployment` uses recreate-style slot replacement with a readiness gate:

- **Canary gate**: The first replacement slot stays held until every member `Pod` passes
  `/gpustack/v1/ready` and confirms the target `dispatch_manifest_digest` on
  `/gpustack/v1/runtime_config`. Sibling replicas stay on the previous kernel until the canary
  converges.
- **Recreate capacity trade-off**: Because each slot deletes the old replica before creating the
  replacement to avoid double GPU quota, one replica of serving capacity is unavailable during each
  swap. A 1-replica role experiences brief downtime during promotion and rollback.
- **Automatic rollback and quarantine**: If the canary fails readiness past
  *`rollout.failureTimeoutSeconds`* or reports `unsupported_kernel_artifact`, the forger reverts
  *`kernelArtifactRef`* to the previous artifact (or `nil` for stock kernels) and sets
  `status.quarantined: true` on the failed `ModelKernelArtifact`.

Quarantine persists across `ModelDeploymentForger` recreation, and quarantined artifacts are never
promoted or newly mounted.

### SLO canary gate

Enable *`rollout.sloGate`* (paired with *`roles[].slo`* or targets derived from a bound
`ModelDeploymentScaler`) to hold replacement slot 1 before advancing remaining replicas:

- **Slot-1 observation**: Replacement slot 1 holds for *`sloGate.observationWindowSeconds`* until
  at least *`sloGate.minSamples`* completed requests settle on `/gpustack/v1/goodput_window` and,
  when *`requireKernelDispatchHits`* is `true`, worker-rank dispatch counters confirm live forged
  kernel execution (including `CUDAGraph` replay hits).
- **Verdict handling**: Only a `Pass` verdict lets replacement slot 2 start. A `Fail` verdict
  (`CanarySLORegression` or `KernelNotDispatched`) rolls back slot 1 and quarantines the
  `ModelKernelArtifact`. Exceeding *`maxInconclusiveWindows`* or *`failureTimeoutSeconds`* without a
  comparable sample reverts slot 1 without quarantining the artifact.

### Covered key reopen

Each role tracks `status.roles[].sloState` (`sloFingerprint`, `promotedGoodputBaseline`,
`reopenAttempts`, `lastReopenTime`):

- **Stable fingerprint**: `sloFingerprint` hashes only normalized SLO target and declared-topology
  fields (`roles[].parallelism.declared`, `modes`, `loadBalance`), so live baseline throughput or
  latency jitter never triggers probe churn during cooldown.
- **Bounded reopen**: Changing `sloFingerprint` or observing two consecutive Goodput-deficit windows
  reopens previously covered kernel keys within *`maxReopenAttempts`* (default `3`) per
  *`reopenWindowSeconds`* (default `86400`), resetting `reopenAttempts` to `0` on a newly promoted
  artifact digest or topology change. Unreachable gaps record `SLOGapUnreachableByKernel`, and
  exhausted budgets record `ReopenBudgetExhausted`.

## Upgrade and downgrade

Upgrading to an operator release with `ModelDeploymentForger` causes zero rollout churn for existing
`ModelDeployment`s that omit *`spec.roles[*].kernelArtifactRef`*.

Before downgrading to an operator version that predates `ModelDeploymentForger` and
`ModelKernelArtifact`, complete these steps in order:

1. Delete all `ModelDeploymentForger` resources across all namespaces and confirm all
   `ModelDeploymentForgerStateArtifact` resources are cleaned up.
2. Clear *`spec.roles[*].kernelArtifactRef`* on any `ModelDeployment` using forged kernels and wait
   for replicas to roll back to stock engine kernels.
3. Delete all `ModelKernelArtifact` resources so `NodeModelStore.spec.pinned` releases forged
   digests for normal watermark collection.
4. Clear *`spec.registryExport`* on any `ModelStore` resources and clear
   `modelManager.registryExport.secretNames` in Helm values if configured.

## Troubleshooting

Inspect the forger, its generated `ModelKernelArtifact`s, its state artifacts, and the target
`ModelDeployment`:

```bash
kubectl -n <ns> get mdf,mkart,mdfsa
kubectl -n <ns> describe mdf <forger-name>
kubectl -n <ns> get md <deployment> -o jsonpath='{range .status.conditions[*]}{.type}={.status} {.reason}: {.message}{"\n"}{end}'
```

### Observing a forge

Confirm a forge pass started, progressed, or settled through four signals:

- **Role phase and generation**: `mdf` `status.roles[].phase` advances through `Idle` → `Probing` →
  `Forging` → `Verifying` → `Publishing` → `Promoting` → `Idle`, while `activeGeneration`
  increments, `activeSandbox` names the live `ForgeSandbox` `Pod`, and `generations[0]` records the
  latest outcome and usage bill.
- **Lifecycle Events**: `kubectl describe mdf <name>` records `ProbeCompleted` (or
  `NoEligibleBottlenecks`), `SandboxCreated`, `ForgeStatePublished`, `KernelArtifactCreated`,
  `ArtifactPublished`, `PromotionStarted`, and `GenerationPromoted` (or `GenerationRolledBack` /
  `Quarantined`).
- **Artifacts and target annotations**: `mkart` and `mdfsa` objects appear once ingested into
  `NodeModelStore`; on the target `ModelDeployment`, `forger-binding`, `forger-window`, and
  `forger-decision` annotations show active lease ownership, probe/canary holds, and committed
  kernel decisions.
- **Live scrape**: `GET /apis/worker.gpustack.ai/v1/namespaces/<ns>/modeldeploymentforgers/<name>/metrics`
  reports live sandbox progress when the runner serves `:9095/metrics?format=json`.

### Conditions to watch

`ModelDeploymentForger` reports five conditions; separate transient holds (self-healing) from
persistent holds (require a spec edit):

| Resource and condition | Healthy value | Transient hold | Persistent hold |
|---|---|---|---|
| `mdf` `Bound` | `True` (`Bound`) | — | `False` (`TargetNotFound`, `AlreadyBound`, `TargetReplaced`, `InvalidBinding`) |
| `mdf` `Active` | `True` (`Active`) | `False` (`ShadowMode`, `ObserveOnlyMode`) | `False` (`Suspended`) |
| `mdf` `Blocked` | `False` (`NoBlock`) | `True` (`RolePaused`, `RuntimeControlUnsynced`, `RetirementInProgress`, `SandboxQuotaPending`, `KnowledgePackNotReady`) | `True` (`BudgetExhausted`, `UnverifiedRunnerPromotionBlocked`, `PinnedCapacityExceeded`, `PeerSyncDisabled`, `UnsupportedKnowledgePackSource`) |
| `mdf` `Ready` | `True` (`Idle`, `RollbackCompleted`) | `False` (`InProgress`) | `False` (`Degraded`) |
| `mdf` `RunnerMisconfigured` | `False` (or absent) | — | `True` (`RunnerMisconfigured` after a generation recorded `RunnerFailed` on exit `2`/`3`; edit `spec.sandbox.runner`) |
| `mkart` / `mdfsa` | `Resolved=True`, `Degraded=False`, `Pinned=True` (when active) | `Resolved=False` (`Resolving`) | `Resolved=False` (`SourceLost`, `DigestMismatch`), `Pinned=False` (`PinnedCapacityExceeded`), `mkart` `status.quarantined: true` |

### Day-2 operations

| Operator goal | Action | Effect and notes |
|---|---|---|
| Stage rollout safety | Change *`spec.mode`* (`ObserveOnly` / `Shadow` / `Active`) | Switching to `ObserveOnly` aborts an active sandbox and intentionally skips state ingest. |
| Pause without deleting | Set *`spec.suspend`* to `true` | Releases `forger-binding` on the target `ModelDeployment` while preserving published artifacts. |
| Clear `RunnerMisconfigured` | Edit *`spec.sandbox.runner`* (`image`, `command`, `args`, `env`, `envFrom`) | Changes the runner fingerprint and resumes launches; editing only a referenced `Secret` or `ConfigMap` does not clear the hold. |
| Clear `BudgetExhausted` | Edit *`spec.sandbox`* (for example raise budget env vars) | Changes the sandbox fingerprint, clears `Blocked=True` (`BudgetExhausted`), and resumes with `cumulativeUsage`. |
| Force re-forge of covered keys | Change runner fingerprint, knowledge-pack digest, or *`roles[].slo`* | Reopens previously covered `LocalKernelKey` entries on the next pass. |
| Revert to stock kernels | Set *`spec.suspend`* to `true` (or delete `mdf`) and clear *`roles[*].kernelArtifactRef`* on `ModelDeployment` | Triggers slot-by-slot recreate back to stock engine kernels. |

### Common issues

| Symptom | Signal | Resolution |
|---|---|---|
| Probing or promotion paused | `Blocked=True` (`RolePaused`, `RuntimeControlUnsynced`, `RetirementInProgress`) | Unpause the role, wait for `runtimeControl` sync, or wait for retirement to finish. |
| `ForgeSandbox` stuck pending | `Blocked=True` (`SandboxQuotaPending`) | Free 1 accelerator unit (whole card, partition, or slice) in the target `ClusterQueue` or raise *`sandbox.priorityClassName`*. |
| Multi-node rollout blocked | `KernelsReady=False` (`PeerSyncDisabled`) | Enable `model-store-peer-sync` and set `modelManager.port: 32445` on consumer `Node`s. |
| Previous state not mounted | Generation message `[previousState=Unavailable reason=...]` | Check the `mdfsa`'s served nodes against every `Node` the sandbox may land on, or enable `model-store-peer-sync`. |
| Export not queued | Generation message `[registryExport=<reason> profile=<p>]` | Add the named profile to a matching `ModelStore` *`spec.registryExport`*; see [Registry export opt-in](#registry-export-opt-in). A `RegistryExportQueueFull` or `RegistryExportDisabled` reason names the node's export ledger, not a missing profile. |
| Registry push failing | `nms` `status.registryExports[]` entry `state: Failed` | Read the entry's `reason`; for `AccessDenied`, verify `modelManager.registryExport.secretNames` includes the credential `Secret`, and check the node plugin's log for the full error. |
| No new sandbox is created | `RunnerMisconfigured=True` | Change *`spec.sandbox.runner`* (`image`, `command`, `args`, `env`, `envFrom`) to resume. Editing a referenced `Secret` or `ConfigMap` does not change the runner fingerprint. |
| Forging paused on budget | `Blocked=True` (`BudgetExhausted`), generation `Skipped` (`BudgetExhausted`) | Update *`spec.sandbox`* (for example, raise budget variables in *`spec.sandbox.runner.env`*) to clear the hold and resume forging. |
| Pin ceiling reached | `Blocked=True` (`PinnedCapacityExceeded`) | Delete unused `ModelPrefetch` pins or lower *`rollout.maxRetainedGenerations`*. |
| Knowledge pack blocked | `Blocked=True` (`KnowledgePackNotReady`, `UnsupportedKnowledgePackSource`) | Wait for the hub `ModelArtifact` to resolve in `NodeModelStore`, or use `artifactRef` on clusters below Kubernetes 1.35 / containerd 2.1. |
| Promotion refused | `Blocked=True` (`UnverifiedRunnerPromotionBlocked`) | Set *`sandbox.runner.executionMode`* to `BrokeredIsolatedWorker` or `BrokeredTemplateParameterized` and remove `DevOnly` runner flags before promoting in `Active` mode. |
| Canary rolled back | `Ready=True` (`RollbackCompleted`), `mkart` `status.quarantined: true` (`CanarySLORegression`, `KernelNotDispatched`) | Inspect `/gpustack/v1/goodput_window`, worker-rank kernel dispatch counters, and `ForgeSandbox` verification traces before re-forging. |
| Reopen skipped | Generation `Skipped` (`SLOGapUnreachableByKernel`, `ReopenBudgetExhausted`) | Scale replicas or parallelism when non-overlapped kernel share cannot close the Goodput gap, or wait for *`reopenWindowSeconds`* / promote a new kernel digest. |

---

**See also** — [Model Deployment Configuration](/gpustack-operator/main/docs/modules/model-deployment/configuration/index.md) (role fields, rollout behavior, and admission rules) · [Online Runtime Control](/gpustack-operator/main/docs/modules/model-deployment/runtime-control/index.md) (live parameter tuning and role pause) · [Model Deployment Scaling](/gpustack-operator/main/docs/modules/model-deployment/scaling/index.md) (`ModelDeploymentScaler` coexistence) · [Model Store Operations](/gpustack-operator/main/docs/modules/model-delivery/operations/index.md) (`NodeModelStore` cache and watermark collection)

**Next** → [Model Deployment Scaling](/gpustack-operator/main/docs/modules/model-deployment/scaling/index.md) — configure automated replica scaling alongside kernel forging.
