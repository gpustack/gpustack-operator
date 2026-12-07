# Model Deployment Forger Internals

Evidence: contract. Exact contracts for `LocalKernelKey`, FlashInfer Trace schemas,
`gpustack-engine-sentinel` `/gpustack/v1/probe` and kernel loading, `/ingest/v1/trees` security,
runner exit codes and the misconfigured hold, campaign state ingest ordering, registry export
pushes, store-local `Kind: Kernel` isolation, and the 3-voice `NodeModelStore.spec.pinned` union.

## Contents

- [LocalKernelKey contract](#localkernelkey-contract)
- [FlashInfer Trace and manifests](#flashinfer-trace-and-manifests)
- [Runner exit codes](#runner-exit-codes)
- [Sentinel probe and loader](#sentinel-probe-and-loader)
- [Local emptyDir ingestion](#local-emptydir-ingestion)
- [State ingest ordering](#state-ingest-ordering)
- [Registry export pipeline](#registry-export-pipeline)
- [Content-class CSI isolation](#content-class-csi-isolation)
- [Single-writer pin union](#single-writer-pin-union)
- [Bindings and metrics](#bindings-and-metrics)

## LocalKernelKey contract

`pkg/modelkernelkey` identifies single-GPU operator specializations in canonical 6-segment form:

```text
<engine>/<engineVersion>/<manufacturer>/<arch>/<opFamily>/<signatureHash16>
```

### Canonical signature hash

- **`signatureHash16`**: First 16 lowercase hex characters (64 bits) of SHA-256 over compact,
  sorted-key JSON of `{constAxes, constants, inputDtypes, outputDtypes}` with HTML escaping
  disabled.
- **`constAxes` vs dynamic `var` axes**: `FilterConstAxes` hashes only static per-rank
  compile-time dimensions (after *TP*/*EP* sharding) and strips dynamic runtime axes (`batch`,
  `batch_size`, `bs`, `context_len`, `kv_len`, `max_num_tokens`, `max_seq_len`,
  `num_decode_tokens`, `num_prefill_tokens`, `num_requests`, `num_seqs`, `num_tokens`, `q_len`,
  `seq_len`, `seq_length`, `sequence_length`, `token_count`, `total_tokens`).
- **Segment normalization**: `engine` is lowercase (`vllm`, `sglang`); `engineVersion` strips build
  metadata (`+cu128`, `+rocm6.3`, git/dirty suffixes) and collapses patch/micro/post releases to
  canonical `major.minor` (`0.8.5` and `0.8.6` → `0.8`) while keeping pre-release tags (`0.9rc1`,
  `0.9-rc.1`, `0.9.dev0`, `0.9a1`, `0.9b2`) isolated; `manufacturer` and `arch` match
  `pkg/nodefeature` labels (e.g., `nvidia/sm_90a`, `amd/gfx942`, `ascend/910b`).

### Allowed and excluded operators

| Category | Members |
|---|---|
| Allowed `OpFamily` | `rmsnorm`, `layernorm`, `rope_kv_append`, `activation_quant`, `moe_router_topk`, `moe_permute_unpermute`, `paged_attention`, `ragged_prefill_attention`, `mla_local`, `speculative_verify`, `sampling_logits`, `custom_elementwise_fusion` |
| Excluded collectives | `nccl*`, `rccl*`, `hccl*`, `nvshmem*`, `rocshmem*`, `msccl*`, `all_reduce`, `all_gather`, `reduce_scatter`, `all_to_all`, `fused_all_reduce*` |
| Excluded block-scaled GEMM | `deep_gemm*`, `fp8_blockwise_gemm`, `mxfp8_gemm`, `nvfp4_gemm`, `fp4_gemm`, `cutlass_block_scaled_gemm`, `block_scaled_gemm` |
| Excluded dense GEMM | `cublas*`, `hipblas*`, `rocblas*`, `aten::mm`, `aten::addmm`, `aten::bmm`, `aten::matmul`, `gemm`, `matmul`, `bmm`, `addmm`, standalone `mm` |

Collectives and block-scaled GEMMs are checked before dense GEMMs and allowed names so hybrid
symbols such as `fused_all_reduce_rmsnorm` never bypass exclusion.

## FlashInfer Trace and manifests

`ForgeSandbox` mounts input files read-only at `/var/run/gpustack/forge/input/` (from an
owner-referenced `ConfigMap` capped at `512 KiB`) and stages outputs in `forge-output` at
`/var/run/gpustack/forge/output/`.

### Input and Trace schemas

| File | Schema / format | Contents |
|---|---|---|
| `forge-request.json` | `gpustack-forge-request/v1` | `engine`, `engineVersion`, `manufacturer`, `architecture`, `targetKernelKeys`, `baselineLatenciesUs`, `perKernelTimeoutSeconds`, `minSpeedupRatio` (default `1.05`, min `1.01`), `atol` (`1e-2`), `rtol` (`1e-2`), and optional `topology`, `slo`, `trafficSnapshot`, `previousStateAttestation`, `cumulativeUsage` (copied from `status.usage` when non-nil). |
| `definitions/<op>.json` | `flashinfer-trace/v1` `Definition` | `name`, `op_type`, `local_kernel_key`, `axes` (`const`/`var`), `inputs`, `outputs`, `reference` PyTorch specification. |
| `workloads/<op>.jsonl` | `flashinfer-trace/v1` `Workload` | `uuid`, `definition`, `local_kernel_key`, `axes` (concrete `var` values), `inputs` (synthetic descriptors; never raw prompt tokens), `observed_duration_us`, `call_count`. |

### Runner budget

The operator halves `spec.sandbox.activeDeadlineSeconds` and gives the runner at most that half.
The other half stays reserved for `forge-verifier` (up to `300` seconds per candidate subprocess),
the `forge-hold` container (up to `600` seconds), the ingest call (`120` seconds), and the Kueue
queueing time the deadline already includes. With `int32` arithmetic:

```text
runnerBudget = deadlineSeconds / 2
maxKeys = max(1, runnerBudget / 60)
n = min(len(keys), maxKernelsPerGeneration, maxKeys)
perKernelTimeoutSeconds = runnerBudget / n   (0 when n == 0)
```

`keys` are the probe-selected kernel keys for the generation. The `ForgeRequest` carries the first
`n` keys and `perKernelTimeoutSeconds`, so `n × perKernelTimeoutSeconds` never exceeds the runner's
half. The operator logs the trimmed count (`len(keys) - n`) as a `ForgeKeysTrimmed` event naming
the role and generation. A verifier that overruns its half ends the generation as `SandboxTimeout`.

### Output manifest and report

`initContainer: forge-runner` writes `solutions/<id>.json` (`Solution`), `kernels/<id>/*`,
`traces/<id>.json` (`Trace`), and `dispatch-manifest.json` (`gpustack-forge-dispatch/v1`):

```json
{
  "schemaVersion": "gpustack-forge-dispatch/v1",
  "compatibility": {
    "engine": "vLLM",
    "engineVersion": "0.8.5",
    "manufacturer": "nvidia",
    "architecture": "sm_90a"
  },
  "entries": [
    {
      "localKernelKey": "vllm/0.8/nvidia/sm_90a/rmsnorm/0123456789abcdef",
      "definition": "rmsnorm_d4096",
      "solutionPath": "solutions/rmsnorm_v1.json",
      "solutionSha256": "sha256:...",
      "libraryPath": "kernels/rmsnorm_v1/kernel.py",
      "librarySha256": "sha256:...",
      "entrypoint": "run",
      "tracePath": "traces/rmsnorm_v1.json",
      "traceSha256": "sha256:...",
      "baselineLatencyUs": 100.0,
      "forgedLatencyUs": 80.0,
      "speedupRatio": 1.25
    }
  ]
}
```

After `forge-runner` (and `forge-stage-sentinel` in `External` mode) exits `0`,
`initContainer: forge-verifier` mounts `forge-output` read-only and writes
`forge-verified/verification-report.json` (`gpustack-forge-verification/v1`, `16 MiB` `emptyDir`).

The verifier asserts `overallStatus: "PASSED"` (requiring `failedCount == 0` and `passedCount > 0`,
so all entries must pass), `evaluation.status == "PASSED"`, element-wise `allclose` within `atol`
and `rtol` (`allclose_passed: true`), and `speedup_factor >= minSpeedupRatio`.

### Sandbox pod contract

`pkg/modelforger.BuildSandboxPod` and `ModelDeploymentForgerWebhook` enforce the PodSpec-style
`spec.sandbox` contract:

| Surface | Fields and bounds | Rendering and isolation |
|---|---|---|
| Pod envelope | `priorityClassName`, `activeDeadlineSeconds` (`60..14400`, default `1800`), `outputSizeLimit` (`64Mi..16Gi`, default `2Gi`), `imagePullSecrets` (`<= 32` valid DNS-1123 subdomain names, no duplicates) | PSA `baseline`-hardened (`Privileged: false`, `ReadOnlyRootFilesystem: true`, `AllowPrivilegeEscalation: false`, `Capabilities.Drop: ["ALL"]`, `SeccompProfile: RuntimeDefault`; `RunAsUser`/`RunAsNonRoot`/`FSGroup` intentionally unset so stock verifier and GPU/ROCm runner images use their default `USER`) with bounded `/tmp` `emptyDir` (`2Gi`) and TCP `9095` `metrics` port on `forge-runner`. When `network-isolation-pod-cidrs` is configured, `NetworkIsolationReconciler` reconciles namespace-shared `gpustack-forger-sandbox-isolation` (ingress TCP `9095` from operator namespace; egress to operator-namespace broker ports `8080`/`443`/`8443`, `0.0.0.0/0` except configured pod CIDRs, and port-scoped DNS `53`). `imagePullSecrets` merges target `role.imagePullSecrets` followed by `sandbox.imagePullSecrets` (deduplicated in order) so `forge-verifier` still pulls private engine images; main container `forge-hold` runs `gpustack-operator model-forger hold`. |
| `runnerMode` & `runner` | `External` (default; requires `runner != nil` in `Shadow`/`Active` modes — optional in `ObserveOnly` — and `runner.image` `<= 512` chars matching `forger-allowed-runner-image-prefixes` when provided) or `Mock` (rejects non-nil `runner`, running `gpustack-operator model-forger mock` and `model-forger verify`); `imagePullPolicy` (`Always`, `Never`, `IfNotPresent`); `command` & `args` (`<= 64` entries, `<= 4096` bytes each, no NUL `\x00`) | `runner.{imagePullPolicy,command,args,env,envFrom}` renders strictly on `initContainer: forge-runner` and is never passed to `forge-stage-sentinel`, `forge-verifier`, or `forge-hold`. `TerminationMessagePolicy: FallbackToLogsOnError` is set on both `forge-runner` and `forge-verifier`, parsed via `LastNonEmptyLine` for the last non-empty line. |
| `runner.env` & `runner.envFrom` | `env` (`<= 64` unique valid env names `<= 256` chars; mutually exclusive `value` vs `valueFrom.{configMapKeyRef,secretKeyRef}`, no downward API); `envFrom` (`<= 16` entries, exactly one of `configMapRef` or `secretRef`, optional valid `prefix`) | Case-insensitive `GPUSTACK_FORGE_*` names and `envFrom[].prefix` values are rejected at admission and stripped defensively in `BuildSandboxPod`. `GPUSTACK_FORGE_INPUT_DIR`, `GPUSTACK_FORGE_OUTPUT_DIR`, `GPUSTACK_FORGE_STATE_DIR`, and `GPUSTACK_FORGE_PREVIOUS_STATE_DIR` are always injected in `Env` (state variables empty when disabled or unmounted) so Kubernetes prioritizes them over `EnvFrom`. |
| `sandbox.stateOutput` & step wrapper | `stateOutput.enabled` (default `false`), `stateOutput.sizeLimit` (`64Mi..1Gi`, default `256Mi`); requires non-empty `runner.command` when `enabled=true` in `External` mode | Mounts `forge-state` `emptyDir` writable at `/var/run/gpustack/forge/state` on `forge-runner` only. Adds `forge-step` `emptyDir` (`1Mi`) and `gpustack-step-v1` wrappers on `forge-runner` and `forge-verifier` (`model-forger run-step` in `Mock`, `/bin/sh` + `gpustack_engine_sentinel.forge_step` in `External`) that record the real exit code into `/dev/termination-log` and exit `0` to kubelet so `forge-hold` stays alive across non-zero exits until state ingest finishes. |
| `sandbox.registryExport` | `registryExport.profile` (DNS-1123 label; optional, no default) | Admission validates syntax only; publishing passes the profile id to `/ingest/v1/trees` and resolves it from the seed node's `NodeModelStore.spec.registryExport`. |
| Host & accelerator `resources` | Positive `cpu`, `ram`, `localStorage` (`ephemeral-storage`); `acceleratorSlicedMemoryPercentage` (`0..100`), `acceleratorSlicedCoresPercentage` (`0..100`, requires `memory > 0`), `acceleratorPartitionedProfile` (`<= 64` chars, mutually exclusive with slicing) | Applied to sequential `initContainer`s `forge-runner` and `forge-verifier` (effective `Pod` request of `1` unit): `Exclusive` whole-card default (`<vendor>/<dev>: 1`), `Partitioned` (`.partitioned: 1` + `.partitioned.<kind>-<profile>: 1`), or `Sliced` (`.sliced: 1` + `.sliced.memory-percentage` + `.sliced.cores-percentage`). `/tmp` mounts a bounded writable `emptyDir` (`2Gi`) so container root filesystems stay `ReadOnlyRootFilesystem: true`. |

## Runner exit codes

`model_deployment_forger_phases.go` maps a terminated `forge-runner` to one of three outcomes in
`reconcileSandboxRole`. The guide's [Runner exit codes](../docs/modules/model-deployment/forger/index.md#runner-exit-codes)
owns the table and what an operator does about each outcome; this page says why the three
outcomes differ.

Exit `1` is a finished search with nothing to verify, so it is a skip and not a failed attempt.
Exit `2` and `3` are setup errors: the same spec reproduces them on every attempt, and an unbounded
retry would burn one accelerator slot per cooldown. Every other exit is a one-off runner fault that
retries on the ordinary cooldown.

Any non-zero exit whose termination message begins with `BUDGET_EXHAUSTED` records the generation
as `Skipped` (`Reason: BudgetExhausted`) and sets `Blocked=True` (`Reason: BudgetExhausted`).
That hold keys on the `spec.sandbox` fingerprint and pauses further sandbox creation until
`spec.sandbox` changes.

The hold keys on the runner fingerprint, recorded ahead of the exit code in the condition
message. The fingerprint is a 16-hex-character SHA-256 over the effective runner spec: mode,
image, command, args, each `env` name, value, and source, and `envFrom`.

Storing it in the message survives worker restarts and adds no field; the pause check parses it
back from the message's fixed front (`runner <fingerprint> exited with code ...`), which only
this package writes. The termination reason rides the same message (`FallbackToLogsOnError` on
the runner container feeds it), trimmed to `512` characters on status fields.

A `secretKeyRef` contributes its reference, never the Secret's value. Reading values would put
tenant credentials in the decision path, and rotating a token would reopen every key the runner
covered and force a pointless re-forge. Releasing the hold therefore takes a change to
`spec.sandbox.runner`, not a Secret edit. A message that does not parse also releases the hold
(`RunnerReconfigured`), so a stale condition cannot pin a forger forever.

The hold runs twice: at `reconcileIdleRole`, before a probe starts, and again at
`launchForgeSandbox`, where every launch path converges. The second check closes the race of a
role whose probe completed while the condition landed; without it, that role would still launch
a sandbox.

## Sentinel probe and loader

### Probe HTTP wire contract

`gpustack-engine-sentinel` serves `/gpustack/v1/probe` (`5s` worker client timeout per call):

| Method | Purpose | Guardrails and codes |
|---|---|---|
| `POST /gpustack/v1/probe` | Arm a probe (`expected_boot_id`; `steps` must be in `[3, 5]` (default `4`); out-of-range values return `400 invalid_argument`) | `400 invalid_argument`, `409 boot_id_mismatch`, `409 probe_in_progress`, `409 role_paused`, `429 probe_cooldown` (`GPUSTACK_PROBE_MIN_COOLDOWN_SECONDS`, default `60`), `422 unsupported_engine_version` |
| `GET /gpustack/v1/probe` | Read state and distilled `Definition` + `Workload` JSON (`<= 512 KiB`) | Strips dense/block-scaled GEMM and collectives; zero prompt/tensor values |
| `DELETE /gpustack/v1/probe` | Abort active probe and purge staging directory | Restores rank-0 probe hooks and immediately unlinks `/dev/shm/gpustack-probe/<probe_id>/` |

### Staging and engine hooks

- **`/dev/shm` budget**: Temporary traces stage under `/dev/shm/gpustack-probe/<probe_id>/` with a
  wall-clock cap of `15s` and byte cap `min(64 MiB, 5% of shmSize)`. All ranks' raw trace files
  unlink in a `finally` block; only the API-server latch sweeps orphaned directories older than
  `60s` on startup.
- **Engine dispatch**: vLLM dispatches step-counted `torch.profiler.profile` to the rank-0 GPU
  worker via `collective_rpc(..., unique_reply_rank=0)` (returning `422 unsupported_engine_version`
  if the RPC hook is absent). SGLang invokes `TokenizerManager.start_profile` in-process with
  `record_shapes=True` and cleans up every TP rank's `*-TP-<rank>*.trace.json.gz`.
- **Startup kernel loader**: When `GPUSTACK_KERNEL_ARTIFACT_DIR=/var/lib/gpustack/kernels` is set,
  sentinel lazily loads `dispatch-manifest.json` before CUDA Graph capture without mutating
  `VLLM_PLUGINS` or `argv`. Each rank reports `loaded_kernel_keys`, `dispatch_manifest_digest`,
  and optional `kernel_load_error` (`unsupported_kernel_artifact`) on `GET /gpustack/v1/runtime_config`
  and `GET /gpustack/v1/ready`. `ModelDeployment` folds `KernelManifestDigest` into
  `ModelDeploymentCompileCacheInput` to isolate Inductor/Triton compile caches per generation.

## Local emptyDir ingestion

`model-manager` serves `POST /ingest/v1/trees` on its HTTPS secure port (`32444`), accepting
`kind: "kernel"` (default) or `kind: "forgeState"` with strict JSON decoding (`DisallowUnknownFields`):

1. **Projected token and TLS verification**: The worker dials the seed `Node`'s `model-manager` `Pod`
   IP using a projected `ServiceAccount` token with audience `gpustack-model-ingest` (`3600s` TTL)
   and verifies the serving TLS certificate against `model-manager`'s `ca.crt` and `Service`
   `ServerName`. `model-manager` validates the token via `TokenReview` against
   `system:serviceaccount:<ns>:<--ingest-service-account>`.
2. **Live ownership and split init barrier**: Using `APIReader`, `model-manager` verifies
   `activeSandbox.podUID == req.PodUID`, that the `Pod` runs on `d.NodeID` with controller
   `ownerReference` matching the forger UID, and that the init barrier passes by kind. Sandboxes
   enforce PSA `baseline` ROFS hardening with image-default `USER` (`RunAsUser`/`RunAsNonRoot`
   unset) and random nonces to prevent pre-creation adoption.

   `Kernel` requires both `forge-runner` and `forge-verifier` `Terminated` with `ExitCode == 0`;
   `ForgeState` requires `sandbox.stateOutput.enabled == true` and `forge-runner` `Terminated` with
   any exit code.

3. **Tree validation**: `model-manager` reads
   `<kubeletDir>/pods/<podUID>/volumes/kubernetes.io~empty-dir/` (`forge-verified` + `forge-output`
   for `Kernel`, `forge-state` for `ForgeState`), walks files via `os.OpenRoot` with
   `O_NOFOLLOW|O_NONBLOCK` and `Nlink == 1`, and enforces caps (`MaxFiles = 1024`, depth `<= 16`,
   path `<= 256`).

   `Kernel` allows `<= 2 GiB` default (up to `spec.sandbox.outputSizeLimit`, max `16 GiB`).
   `ForgeState` allows `<= 256 MiB` default (`64 MiB..1 GiB`) and validates `snapshot-manifest.json`
   (`gpustack-forge-snapshot/v1`, `<= 4 MiB`), so multi-file campaign snapshots pack into one
   deterministic archive under `GPUSTACK_FORGE_STATE_DIR`.
4. **Streaming copy and publish**: `model-manager` reserves capacity with `gc.Collector.Reserve`,
   streams files in `64 KiB` chunks into `<root>/partial/` while hashing every byte in a single
   pass, verifies `dispatch-manifest.json` (`Kernel`) or every member against `snapshot-manifest.json`
   (`ForgeState`), fsyncs `manifest.json` (`0600`), publishes
   `store.Marker{Source: "Forge", Kind: "Kernel" | "ForgeState"}`, and flushes `NodeModelStore.status`.

## State ingest ordering

The campaign state dies with the sandbox's `emptyDir`, so `publishForgeState` runs above every
cleanup branch in `reconcileSandboxRole`: a settled ingest precedes the timeout, runner-exit,
verifier-failure, and Pod-failure paths, whatever the kernel verdict will be.

An open ingest keeps the sandbox untouched and retries until a grace of `10` minutes past the
Pod deadline passes; by then the Pod is `Failed` and holds no accelerator, so the wait costs a
Pod object only. The guide's
[State ingestion and mounts](../docs/modules/model-deployment/forger/index.md#state-ingestion-and-mounts)
owns the user-facing contract.

The server splits the init barrier by kind: a kernel tree requires `forge-runner` and
`forge-verifier` both exited `0`; a state tree requires `forge-runner` terminated with any exit
code, because the runner writes the state before it exits.

`status.roles[].forgeStateRef` is the resume marker, and the worker writes it to the API before
anything else happens. A failed status write keeps the ingest open, so the next pass re-ingests
the same tree.

That retry is idempotent by digest: the artifact name derives from forger, role, and
generation, so the re-ingest reaches `AlreadyExists` under the same name, and that answer is an
adoption when the forger UID, role, generation, and digest all match. Any other content under
the name is an `ArtifactNameConflict` skip.

The user-initiated aborts — suspend, a replaced target, forger deletion, a role removed from
the spec, a switch to ObserveOnly — skip the gate on purpose. They record no generation
outcome, so the resume reuses the generation number, and a state artifact ingested on those
paths would collide with the next run of that number.

A state tree has no verification report, so its own manifest is the record:
`snapshot-manifest.json` (`gpustack-forge-snapshot/v1`, at most `4 MiB`) lists every member with
digest and length.

The pre-scan parses it, and its digest names the cache reservation because the tree's own
digest is known only after staging. The copy then checks every staged member against it, so
what is verified is what is published: an unlisted, changed, or missing member refuses the
whole tree.

The mount decision covers the selector pool, not one node: Kueue schedules the sandbox after
the Pod is created, so the node is unknown at launch. Every node the hardware selector admits
must report the digest `Ready` in its `NodeModelStore.status.models[]` (`ModelArtifactNodes`
carries counts only) or allow Peer Sync.

Otherwise the mount is withheld as `[previousState=Unavailable ...]` rather than risk a Pod
stuck in `ContainerCreating`; a pool with no node yet withholds nothing, because no node
contradicts the mount. The decision follows `forgeStateRef` alone: writing state and mounting
an earlier one are independent, and a cold start is valid.

The state outcome adds no status field. It rides as a bracketed clause at the head of the
generation message, an Event, and `forgeStateRef` itself. The clause is per-worker memory: a
restart between a fact and the terminal record drops it, while the Event and `forgeStateRef`
survive. That ceiling is accepted until operators need the clauses durable.

## Registry export pipeline

Administrators configure `ModelStore.spec.registryExport.profiles[]` on the public
`worker.gpustack.ai/v1` API, and `NodeModelStoreReconciler` renders the matching store's profiles
onto each matched `Node`'s `NodeModelStore.spec.registryExport`. The guide's
[Export images and status](../docs/modules/model-deployment/forger/index.md#export-images-and-status) owns
the user-facing contract.

The ingest queues the push after the local publish and answers at once, so a slow registry never
holds a generation. Only a profile read that fails for no actionable reason answers `503`, which
the worker's idempotent re-ingest retries; every other refusal still publishes and names its reason
on the response.

By default, `model-manager` receives zero `Secret` `get` permissions. Administrators opt in by
listing push-credential `Secret` names in `modelManager.registryExport.secretNames`, which scopes
the operator-namespace `Role` via `resourceNames`. Each profile carries an optional
`caBundleConfigMap` (omitted trusts only the system root CA pool) and optional `allowedAuthHosts[]`.

The queue is one durable ledger file, `ledger/exports/queue.json`, rewritten whole under a lock
(temporary file, sync, rename). `Enqueue` reaches the disk before the ingest answers, and `Pending`
exports are protected from garbage collection (`gc.Collector`) so an unpushed tree stays on disk; a
file that does not parse starts empty rather than keep the plugin down.

Records key on digest and repository, so the worker's idempotent re-ingest adds nothing; at
`256` records the ledger evicts its oldest finished entry, and a ledger of only `Pending` records
refuses a new one (`RegistryExportQueueFull`).

The image is OCI 1.1: one gzip-compressed tar layer, a minimal config, and a manifest with
`ai.gpustack.manifest.digest`, `ai.gpustack.manifest.kind`, `ai.gpustack.namespace`,
`ai.gpustack.forger`, `ai.gpustack.role`, `ai.gpustack.generation`, and
`org.opencontainers.image.created`, tagged with the tree's digest hex. Deterministic packing
rebuilds byte-identical blobs for digest reconciliation after a restart.

The push client uses `github.com/google/go-containerregistry/pkg/v1/remote` behind a policy
`http.RoundTripper` that enforces `https`-only transport (at most five redirects, never plain
`http`) and scopes credentials to the configured registry host plus `allowedAuthHosts`. Redirects
and Bearer realms outside that set (or carrying userinfo) never receive credentials, while foreign
upload-location `401`/`403` responses retry as `RegistryUnavailable`.

Bodies replay, and a refused credential re-reads the `Secret` once before failing. Logs scrub
credentials and URL queries. Before any retry the attempt reconciles by digest (`HEAD` on the
recorded image digest), so a push that timed out after the registry committed is not repeated.

A record gets `5` attempts, waiting `1` minute, `5` minutes, `15` minutes, then `1` hour
(repeated); terminal refusals spend no further attempts. One push runs at a time per `Node`, and
outcomes write to `NodeModelStore.status.registryExports[]` including `profile`.

The reason vocabulary is closed: `InvalidRequest`, `AccessDenied`, `RegistryUnavailable`,
`RegistryExportUnavailable`, and `SourceUnavailable`, plus the queue refusals
`RegistryExportQueueFull` and `RegistryExportDisabled`.

Every export-outcome reason lands in `NodeModelStore.status.registryExports[]` and generation
messages, while the queue refusals appear only in generation messages. The set must stay auditable
and name no tenant and no credential.

## Content-class CSI isolation

| Surface | Mechanism | Enforcement |
|---|---|---|
| Store marker (`store.Marker`) | `Kind: "Kernel"`, `"ForgeState"`, vs `""` / `"Model"` | Preserved in `<root>/published/<hex>` and `peer.Listing.Kind` across `/peer/v1/trees/{hex}` |
| CSI `volumeAttributes` | `artifactKind: "ModelKernelArtifact"`, `"ModelDeploymentForgerStateArtifact"`, or `"ModelArtifact"` | `ResolveArtifactKind` routes to `ModelKernelArtifact`, `ModelDeploymentForgerStateArtifact`, or `ModelArtifact` lookup |
| `authorizeKernelMount` | Informer lookup in `csi.storage.k8s.io/pod.namespace` | Requires matching `UID`, `nodeStore` or `huggingFace` source, `Resolved=True`, `status.quarantined == false`, and `manifestDigest` |
| `authorizeStateMount` | Informer lookup in `csi.storage.k8s.io/pod.namespace` | Requires matching `UID`, `nodeStore` source, `Resolved=True`, and `manifestDigest` |
| `authorizeMarkerKind` | Reads `Store.ReadMarker(hex)` before bind mount | Enforces 1:1 class match (`Kernel` ↔ `ModelKernelArtifact`, `ForgeState` ↔ `ModelDeploymentForgerStateArtifact`, `""`/`Model` ↔ `ModelArtifact`), refusing mismatches with `PermissionDenied` |

## Single-writer pin union

`ModelPrefetchReconciler` (`pkg/worker/controllers/worker/node_model_store_pins.go`) is the sole
writer of `NodeModelStore.spec.pinned`, watching `ModelPrefetch`, `ModelKernelArtifact`,
`ModelDeploymentForgerStateArtifact`, `ModelDeploymentForger`, and `ModelDeployment`. For each node,
it computes the sorted, deduplicated union across three voices under the `256`-entry schema cap:

1. **Priority 1 — `ModelTransfer`**: Admitted `ModelTransfer` source-generation digests reported on
   the node.
2. **Priority 2 — `ModelKernelArtifact` and `ModelDeploymentForgerStateArtifact`**: Non-deleting
   `nodeStore` kernel digests on `seedNode` (while unquarantined and awaiting initial resolution or
   `Ready`; released when `status.quarantined: true`), nodes hosting live `Pod`s referencing
   `spec.roles[*].kernelArtifactRef`, nodes protecting `previousKernelArtifact` during an in-flight
   rollout, and the `seedNode` of each `ModelDeploymentForgerStateArtifact` named by a non-deleting
   forger's `status.roles[*].forgeStateRef`.
3. **Priority 3 — `ModelPrefetch`**: Live `spec.retention.pinned` entries under `allowPinned: true`.

Each node is capped independently at `256` entries (`1 > 2 > 3`, lexicographic tie-break); cap
saturation sets `Pinned=False` (`Reason=PinnedCapacityExceeded`) on excess `ModelKernelArtifact`s and
emits `PinnedCapacityExceeded` warning events without aborting reconciliation for other nodes.

## Bindings and metrics

- **Annotations on `ModelDeployment`**: `modeldeployment.gpustack.ai/forger-binding`
  (`{forgerName, forgerUID, term}`) and `modeldeployment.gpustack.ai/forger-decision`
  (`{decisionID, term, kernelArtifacts}`) are fenced at admission to the operator worker identity
  and co-exist orthogonally with `scaler-binding`.
- **Status usage billing & live subresource**: `status.roles[].generations` is capped at
  `maxItems=1` (latest-only), carrying `generations[0].usage` while `status.usage` idempotently
  accumulates cumulative token, call, cost, and wall-time totals across generations and passes
  `cumulativeUsage` into `forge-request.json`. `GET .../modeldeploymentforgers/<name>/metrics`
  combines persisted status totals with live JSON metrics scraped from active `ForgeSandbox` `Pod`s
  on TCP port `9095`.
- **Worker lifecycle metrics**: `gpustack_forger_probes_total{engine,result}`,
  `gpustack_forger_probe_duration_seconds{engine}`, `gpustack_forger_sandbox_runs_total{mode,result}`,
  `gpustack_forger_promotions_total{outcome}`, `gpustack_forger_rollbacks_total{reason}`, and
  `gpustack_forger_canary_slo_verdicts_total{verdict}`.
- **Worker dispatch and usage metrics**: `gpustack_forger_kernel_dispatch_hits_total{mode}`,
  `gpustack_forger_kernel_compile_bypasses_total`, `gpustack_forger_llm_tokens_total{model,type}`,
  `gpustack_forger_llm_cost_microusd_total{model}`, and
  `gpustack_forger_wall_time_seconds_total{phase}`.

### Usage billing wire contract

External runners opt into two-layer usage billing by emitting non-negative JSON totals in either
`$GPUSTACK_FORGE_OUTPUT_DIR/usage-summary.json` (for kernel or state trees) or a top-level
`"usage"` object inside `$GPUSTACK_FORGE_STATE_DIR/snapshot-manifest.json` (which takes precedence
during state ingest). Malformed or absent usage files are ignored fail-open so accounting never
blocks artifact ingestion:

| Field | Type / bounds | Notes |
|---|---|---|
| `tokenBudget`, `wallTimeBudgetMs` | Non-negative `int64` | Per-generation budgets enforced by the runner |
| `inputTokens`, `outputTokens`, `reasoningTokens`, `totalTokens` | Non-negative `int64` | If `totalTokens` is `0`, `inputTokens + outputTokens` is computed with int64 saturation |
| `modelCalls`, `costMicrousd` | Non-negative `int64` | Total LLM invocations and estimated cost in micro-USD (`1e-6` USD) |
| `wallTimeMs`, `llmDurationMs`, `evalDurationMs`, `decisionDurationMs` | Non-negative `int64` | End-to-end and phase durations in milliseconds |
| `completeness` | `"complete"` or `"partial"` | Case-insensitive; `"partial"` propagates into cumulative `status.usage` |
| `byModel` | Array of objects or map keyed by model name | Each entry holds `model`, token counts, `modelCalls`, `costMicrousd`, `durationMs`; model names truncate on UTF-8 rune boundaries to `<= 256` bytes and > 16 models fold into `"other"` |

### Live sandbox metrics contract

While a `ForgeSandbox` `Pod` is active, the `ModelDeploymentForger` `metrics` subresource queries
each active sandbox on `GET http://<podIP>:9095/metrics?format=json` (`Accept: application/json`,
`2s` per-sandbox timeout, `1 MiB` response cap, HTTP redirects disabled). Serving `:9095` is
optional for custom runners: if the endpoint is absent or unreachable, `/metrics` still returns
persisted `status.usage` and `lastGeneration` while recording `liveSandbox.scrapeError`.

| JSON field | Type | Mapped subresource field |
|---|---|---|
| `active` | `bool` (optional, defaults `true`) | `liveSandbox.active` |
| `runnerPhase` (or `phase`) | `string` | `liveSandbox.runnerPhase` |
| `generation`, `maxGenerations` | `int64` | `liveSandbox.generation`, `liveSandbox.maxGenerations` |
| `activeKernelKey` | `string` | `liveSandbox.activeKernelKey` |
| `candidatesEvaluated`, `candidatesPassed` | `int64` | `liveSandbox.candidatesEvaluated`, `liveSandbox.candidatesPassed` |
| `bestSpeedupByKey` | `map<string, number\|string>` | `liveSandbox.bestSpeedupByKey` |
| `decision` (`{mode,calls,fallbacks,lastAction}`) or flat `decisionMode` / `decisionCalls` / `decisionFallbacks` / `decisionLastAction` | object or scalars | `liveSandbox.decision*` |
| `usage` | Usage object (same schema as above) | `liveSandbox.usage` |
| `startedAt`, `updatedAt` | RFC3339 string or Unix ms/s number | `liveSandbox.startedAt`, `liveSandbox.updatedAt` |

---

**See also** — [Model Deployment Forger](../docs/modules/model-deployment/forger/index.md) (operator guide and troubleshooting) · [Node Model Store](model-delivery-node-store.md) (`NodeModelStore` contract, CSI mounts, and collection) · [Model Deployment Status](model-deployment-status.md) (`KernelsReady` condition and `forger-binding` annotations) · [Model Deployment Internals](model-deployment-internals.md) (compile-cache keys and admission refusals)
