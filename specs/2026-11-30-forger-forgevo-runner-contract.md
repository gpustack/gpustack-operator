# Spec: ModelDeploymentForger: the runner contract, sandbox outputs, and registry export

Status: Shipped
Type: Feature

- **Related Specs**: [2026-11-25-model-deployment-forger.md](2026-11-25-model-deployment-forger.md) · [2026-09-25-node-model-store.md](2026-09-25-node-model-store.md) · [2026-09-27-model-peer-sync.md](2026-09-27-model-peer-sync.md) · [2026-09-25-model-artifact.md](2026-09-25-model-artifact.md) · [2026-11-24-cpu-mock-device-manager-and-e2e-consolidation.md](2026-11-24-cpu-mock-device-manager-and-e2e-consolidation.md)

## Summary

Define the contract of the External `ForgeSandbox` runner and close the
gaps that the closed loop leaves for a real one. No runner release exists yet, so the guide names a
placeholder and the contract, not a product, is what the operator relies on. In phase 1 the operator pins the runner
contract in its guides and tests, gives runner exit codes distinct meanings (no kernel, bad
setup, vendor mismatch), carries the runner's reason into the generation status, fills
`ForgeRequest.perKernelTimeoutSeconds` and trims the requested keys to fit the Pod deadline, and
adds an external-runner leg to the forger e2e case. In phase 2 the operator publishes a second
sandbox output, the campaign state, as a content-addressed artifact of its own kind
(`ModelDeploymentForgerStateArtifact`), ingests it as soon as the runner terminates, and mounts it read-only into
the next generation when the target node can serve it. It also replicates published outputs to
the cluster registry when a forger opts in: model-manager owns the registry configuration and
the credential, pushes asynchronously, and reports the outcome on the `NodeModelStore` status; no
credential crosses the ingest channel. The spec records, with reasons, the designs it rejects:
PVC-backed sandbox state, bucket dispatch in the kernel loader, and `CAP_PERFMON` profiling.

## Motivation

### Goals

1. **G1 · A runner contract in the guide.** The user guide names a placeholder runner image,
   command, and settings shape, states the one entry the operator's own parameters take, and
   admission accepts the example.
2. **G2 · Bounded kernels.** The operator tells the runner how long one kernel may take and asks
   for only as many kernels as the Pod deadline can hold.
3. **G3 · Honest generation outcomes.** A generation that produced no kernel, a runner that is
   misconfigured, and a runner that failed are three different statuses with the runner's reason.
4. **G4 · Outputs beyond kernels.** A generation can publish a second immutable output, and the
   next generation can read it, with no new state service and no volume lifecycle.
5. **G5 · Storage is a backend decision.** Durability and distribution of sandbox outputs are
   properties of NodeModelStore and the cluster's storage, not of the forger.
6. **G6 · Decisions that stick.** Rejected designs are recorded with the mechanism that rejects
   them and the trigger that would reopen them.

### Non-Goals

- Any change to `gpustack-forge-dispatch/v1`, `gpustack-forge-verification/v1`, the input
  ConfigMap layout, or the `forge-verifier` container.
- LLM or agent logic in the operator. The runner carries the agent.
- A PVC, a ConfigMap, or a database for cross-generation forge state.
- Bucket dispatch inside `kernel_loader.py`.
- A diagnostics channel from the verifier to the next generation.
- Changing how covered and quarantined keys are computed.
- Switching a published artifact's source to the registry. The registry holds a replica; the
  artifact keeps its `nodeStore` source.

## Proposal

The operator keeps its role: decide **whether** and **which** kernel to forge from live
profiling, schedule one accelerator in a `restricted` Pod (with network isolation left to cluster
NetworkPolicy), verify independently, publish, promote, roll back. Loopwright stays a generic
managed execution and evolution engine (`command.v1` `direct` checks, `exec` role adapter,
scope/overlay enforcement, portable `campaign-snapshot.v1` export/import), free of Kubernetes CRDs
and kernel DSLs. A future runner adapter (such as `forgevo`) bridges the two inside the Pod: it
consumes `GPUSTACK_FORGE_*` inputs, orchestrates Loopwright over `/tmp`, packs campaign snapshots
into a single deterministic archive under `GPUSTACK_FORGE_STATE_DIR` with `snapshot-manifest.json`,
and emits `gpustack-forge-dispatch/v1` under `GPUSTACK_FORGE_OUTPUT_DIR`. Anything the runner
produces that must outlive the Pod is published the way kernels already are: ingested into the seed
node's `NodeModelStore`, pinned, replicated by Peer Sync, mounted read-only by the next sandbox,
and referenced from the Forger status. State is a sibling artifact kind with its own object, not a
variant of the kernel artifact, so the kernel artifact's schema and lifecycle stay intact.

### User Stories

#### Story 1

As a platform engineer, I want to publish a runner image per vendor and allow its prefix, so
that inference operators can select it with one field.

#### Story 2

As an inference operator, I want the guide's example to work as written and a failed generation
to tell me whether the runner produced nothing, was misconfigured, or crashed, so that I can
act without reading the runner's source.

#### Story 3

As a model-manager owner, I want sandbox outputs to be ordinary content-addressed artifacts of
declared kinds, so that durability, replication, and garbage collection follow the store's rules.

#### Story 4

As a kernel engineer, I want each generation's campaign state available to the next generation
whether or not the kernel passed, so that the search improves across generations.

### Core Features & Acceptance Criteria

#### F1. Runner contract in the guides, in admission, and in the generation outcome (phase 1)

- `docs/modules/model-deployment/forger.md` replaces the `loopwright-forger` example with the
  placeholder runner: `image: <a placeholder runner image>`, `command: [<runner>]`,
  `args: [forge]`, and the runner's own settings through `env` and `envFrom` (a model name, a
  provider token from a `secretKeyRef`, a provider URL). No runner release exists, so nothing in
  the guide describes a real product, and the operator's own parameters enter the runner through
  one entry only: the injected `GPUSTACK_FORGE_*` variables and the input directory. The guide
  states the runner contract: the
  operator-injected `GPUSTACK_FORGE_INPUT_DIR` and `GPUSTACK_FORGE_OUTPUT_DIR`, the reserved
  `GPUSTACK_FORGE_` prefix, the input files, the output files, the exit codes (`0` at least one
  kernel emitted and every emitted entry passed the runner's own check, `1` no kernel passed,
  `2` invalid input, `3` vendor mismatch), and the rule that the runner writes a one-line reason
  to `/dev/termination-log` before any non-zero exit. It states the Pod assumptions: restricted
  security context, no Docker, egress only to the model provider. It states that any change to
  `spec.sandbox.runner` (image, command, args, env names or values, envFrom) changes the runner
  fingerprint and reopens covered keys, so changing the model name re-forges.
- `pkg/modelforger/sandbox.go` sets `terminationMessagePolicy: FallbackToLogsOnError` on the
  runner container, so a runner that wrote nothing to the termination log still yields its last
  log lines.
- Exit-code semantics in the reconciler
  ([model_deployment_forger_phases.go](../pkg/worker/controllers/worker/model_deployment_forger_phases.go)):
  exit `1` records the generation as `Skipped` with reason `RunnerNoKernel`; exit `2` and `3`
  record `RunnerFailed` with the termination message and set the condition `RunnerMisconfigured`,
  after which the role stays `Idle` and does not create a sandbox until the runner fingerprint
  changes; any other non-zero exit records `RunnerFailed` as today and the next pass retries
  after the probe cooldown. The condition carries the message.
- The `forger-allowed-runner-image-prefixes` setting documentation
  ([settings.md](../docs/reference/settings.md)) gains the placeholder runner's registry prefix as its example.
- This spec is listed in the Model Deployment Specs section of
  [docs/README.md](../docs/README.md).
- Acceptance: a test in the webhook package (which may import the controllers; the reverse is
  not allowed) reads the `kind: ModelDeploymentForger` block from the guide, decodes it into the
  CRD, and passes it through `Default` and `ValidateCreate` with the allowed-prefix setting
  enabled; a reconciler test covers exit `1`, `2`, `3`, and `7` with the statuses above and the
  `RunnerMisconfigured` pause and its release on a fingerprint change; a sandbox test asserts
  the termination message policy. `make lint docs` passes.

#### F2. `ForgeRequest.perKernelTimeoutSeconds` and key trimming (phase 1)

- The operator gives the runner at most half of the Pod deadline and asks for only as many keys
  as that half can hold, because the other half must cover the verifier (up to 300 seconds per
  candidate subprocess in [forge_verifier.py](../engine-sentinel/python/gpustack_engine_sentinel/forge_verifier.py)),
  the hold container (up to 600 seconds in [sandbox.go](../pkg/modelforger/sandbox.go)), ingest
  (120 seconds in [ingest_client.go](../pkg/modelforger/ingest_client.go)), and the queueing time
  that the deadline already includes.
- Rule, with `int32` arithmetic: `runnerBudget = deadlineSeconds / 2`; `maxKeys =
  max(1, runnerBudget / 60)`; `n = min(len(keys), maxKernelsPerGeneration, maxKeys)`; the
  request carries the first `n` keys and `perKernelTimeoutSeconds = runnerBudget / n`. The
  operator logs the trimmed count on the generation.
- Acceptance: a table test over deadline `60`, `359`, `360`, `1800`, `14400` and keys `0`, `1`,
  `16` asserts `n × perKernelTimeoutSeconds ≤ runnerBudget` and `n ≤ maxKeys`; the request
  built in the Forging phase carries the field; the internals page states the rule.

#### F3. External-runner e2e and a golden output fixture (phase 1)

- `case-38.sh` Leg B never builds an image: it runs only when `E2E_C38_RUNNER_IMAGE` is set and
  records a SKIP otherwise ([case-38.sh](../.agents/skills/gpustack-operator-e2e/cases/case-38.sh)).
  This spec keeps that switch and adds the inputs an external runner needs: `E2E_C38_RUNNER_COMMAND`
  (default `[forge-runner]`, a placeholder), `E2E_C38_RUNNER_ARGS` (default `[forge]`), `E2E_C38_RUNNER_MODEL`,
  `E2E_C38_RUNNER_LLM_BASE_URL`, and `E2E_C38_RUNNER_TOKEN_SECRET`. If the image is set but the
  token Secret or the model is missing, Leg B records SKIP, not FAIL. The case header names the
  runner image input as the expected external runner and the new inputs in `E2E_C38_` form. While the
  sandbox Pod runs, the case captures the input ConfigMap before any cleanup and asserts
  `perKernelTimeoutSeconds` and the number of `targetKernelKeys`; it asserts exactly the
  operator-injected `GPUSTACK_FORGE_*` variables on the runner container.
- A checked-in fixture `pkg/modelforger/testdata/golden-output/` holds one output tree. Until
  a runner publishes a release the tree is synthetic, written to the shape the validators demand,
  and its README says so; the runner project replaces it with a real run's output and a README
  that records the runner commit, the vendor image, and the command. A test in [pkg/modelforger](../pkg/modelforger/schema.go) validates it with
  `ValidateDispatchManifest`, `ValidateSolution`, and `ValidateTrace`; a test in
  [pkg/modelmanager/ingest](../pkg/modelmanager/ingest/ingest.go) runs the ingest acceptance
  rules (`walkForgeOutput`, `preScanForgeOutput`, file and byte bounds) on the same tree. The
  runner project refreshes the fixture and opens the operator pull request that updates it.
- Acceptance: both fixture tests pass; `make lint agents-shell` passes; Leg B passes with a
  real runner's CUDA image and inputs on a GPU runner and skips otherwise.

#### F4. The campaign state as a sibling artifact kind (phase 2)

The sandbox writes one tree today, the kernel tree, and ingest accepts only a tree with a
passing verification report ([ingest.go](../pkg/modelmanager/ingest/ingest.go)). The campaign
state is a second, independent output with its own object kind.

- **`ModelDeploymentForgerStateArtifact` CRD** (`worker.gpustack.ai/v1alpha1`, short name `mdfsa`): namespaced,
  immutable spec, created only by the operator worker identity. `spec.source.nodeStore` is the
  only source (`manifestDigest`, `seedNode`); `spec.forgerRef { name, uid }`, `spec.role`,
  `spec.generation`, `spec.compatibility` (engine, engine version, manufacturer, architecture,
  copied from the request) identify what the state belongs to. Status reuses `Resolved` and
  `Nodes` from [model_artifact.go](../api/worker/v1alpha1/model_artifact.go). It is a different
  type from `ModelKernelArtifact`, so a `ModelDeployment` cannot bind it as `kernelArtifactRef`
  and the kernel artifact's required fields, retention, and controller stay untouched.
- **Sandbox**: `ModelDeploymentForgerSandboxSpec.stateOutput: { enabled, sizeLimit }` (default
  disabled, 64 MiB..1 GiB, default 256 MiB). When enabled, the Pod gets a second `emptyDir` at
  `/var/run/gpustack/forge/state`, writable by the runner only, and a small `forge-step` `emptyDir`
  plus step wrappers around `forge-runner` and `forge-verifier` that record the real exit code and
  last non-empty failure line into `/dev/termination-log` (`gpustack-step-v1:`) while exiting `0`
  to kubelet so the 0-GPU `forge-hold` container always starts and keeps `forge-state` alive across
  non-zero runner or verifier exits until the worker completes ingest and deletes the Pod. Both
  `GPUSTACK_FORGE_STATE_DIR` and `GPUSTACK_FORGE_PREVIOUS_STATE_DIR` are always injected (empty
  when disabled or unmounted) so `envFrom` can never spoof reserved `GPUSTACK_FORGE_*` variables.
  `/tmp` remains on the container's writable overlayfs bounded by `spec.sandbox.resources.localStorage`
  without `noexec`, so runners can unpack archives, execute scripts, and compile kernels there.
- **Ingest**: `POST /ingest/v1/trees` gains `kind` (`kernel`, the default, or `forgeState`) and
  the request decoder rejects unknown fields. The response carries no version or kind echo: the
  worker and the model-manager ship and upgrade together, and the operator does not support a
  skew between their releases (see Alternatives). A `forgeState` request accepts a tree of regular
  single-link files (streamed in 64 KiB chunks so a single 256 MiB..1 GiB archive uses constant
  memory) whose root `snapshot-manifest.json` (`gpustack-forge-snapshot/v1`) lists every member
  with digest and length; the server verifies it, fsyncs `manifest.json`, and publishes with marker
  `Kind: "ForgeState"` in `gpustack-manifest v1`. The worker authenticates model-manager's ingest
  TLS endpoint using model-manager's own certificate CA (`ca.crt`) and Service `ServerName`.
- **Ordering**: the worker ingests the state tree as soon as the runner container terminates and
  the state directory exists, before verification runs and whatever the kernel verdict will be.
  It creates or updates the `ModelDeploymentForgerStateArtifact` and records `status.roles[].forgeStateRef`
  (name, digest, generation) at that moment. No sandbox cleanup may run before the state ingest
  has been attempted and its outcome recorded, except the user-initiated aborts (suspend, target
  replaced, forger deletion, a role removed from the spec, a switch to ObserveOnly), which abandon
  the generation. The outcome is
  recorded as a bracketed clause at the head of the generation's message
  (`[forgeState=ForgeStatePublished ...]`, `[forgeState=ForgeStateSkipped reason=...]`), in
  `status.roles[].forgeStateRef` (the durable resume marker), and in an Event; no new field. The ingest is idempotent by digest,
  so a worker restart re-ingests the same tree without a second artifact.
- **Mount**: the next sandbox mounts the referenced artifact read-only at
  `/var/run/gpustack/forge/previous-state` through `model.csi.gpustack.ai` only when every
  node the sandbox may land on (the hardware selector's pool, since the node is unknown at
  launch) serves the digest, read from that node's `NodeModelStore.status.models[]` because
  `ModelArtifactNodes` carries counts only, or has Peer Sync enabled; otherwise the mount is absent and the status records `ForgeStateUnavailable`. A cold
  start is a valid state.
- **Store and driver**: `NodeModelStore` marker kinds gain `ForgeState`
  ([store.go](../pkg/modelmanager/store/store.go)); `ResolveArtifactKind` learns
  `ModelDeploymentForgerStateArtifact` ([config.go](../pkg/modelstore/config.go)); the CSI authorizer accepts a
  `ForgeState` marker only for a `ModelDeploymentForgerStateArtifact` and a `Kernel` marker only for a
  `ModelKernelArtifact` ([authorize.go](../pkg/modelmanager/driver/authorize.go)); Peer Sync
  replicates the new kind like kernels ([server.go](../pkg/modelmanager/peer/server.go)); the
  publish path's content-class check is per kind; materialization and node reporting handle the
  third kind.
- **Pins and retention**: only the artifact named by `forgeStateRef` is pinned on its seed node,
  counted against the node's pin ceiling ([node_model_store_pins.go](../pkg/worker/controllers/worker/node_model_store_pins.go));
  a generation's state artifact is pruned with that generation's kernel artifact unless
  referenced. Kernel retention counts only kernel artifacts.
- Phase 2 may land before a runner writes a state output; it is inert until then. The Loopwright
  campaign snapshot export and import that a runner needs are specified in the Loopwright spec.
- Acceptance: the pipeline test runs node-a ingest of both kinds, Peer Sync
  of the state artifact to node-b, the authorizer's kind matrix, and the mount attributes; the
  mount decision over the node pool is a reconciler test; a
  reconciler test runs a generation whose runner writes state and whose kernel fails
  verification, and asserts that the state artifact exists, `forgeStateRef` is set, and the
  kernel outcome is unchanged; a test kills the worker between the state ingest and the kernel
  ingest and asserts the resume records `ForgeStatePublished` once and proceeds; a test proves
  the pruning and pin rules; a test proves a `ModelDeployment` cannot bind the state artifact.

#### F5. Registry export as an asynchronous replica (phase 2)

The 2026-11-25 spec rejected registry push for kernel delivery because it breaks air-gapped
clusters and pushes write credentials onto tenants. That constraint stands for the default
path. This feature is opt-in per forger, keeps the default path intact, and treats the registry
as cluster infrastructure whose configuration and credentials model-manager owns.

- **Configuration lives in `ModelStore`, rendered into `NodeModelStore`.** Administrators declare
  `ModelStore.spec.registryExport.profiles[]` (writable on the public `worker.gpustack.ai/v1` API
  and automatically propagated to matched nodes across scaling events by `NodeModelStoreReconciler`).
  Each profile holds `id`, `endpoint`, `repositoryPrefix` (placeholders `{namespace}`, `{forger}`,
  `{role}`, `{generation}` only), `credentialSecretRef { name, key }`, optional
  `caBundleConfigMap { name, key }` (omitted trusts the system root CA pool only; there is never an
  option to skip TLS verification), and optional `allowedAuthHosts[]` for registries whose Bearer
  token realm runs on a separate HTTPS host (such as Docker Hub or GitLab). Proxy settings come
  from the store's existing layer fields. model-manager reads only Secrets explicitly listed in the
  chart's opt-in `modelManager.registryExport.secretNames` (enforced via RBAC `resourceNames`,
  empty by default so control-plane Secrets stay unreachable from node plugins).
- **Per-forger opt-in.** `ModelDeploymentForgerSandboxSpec.registryExport: { profile }`; omitted
  means no export and there is no default profile. The webhook validates the syntax; Publishing
  resolves the profile, and a profile that no longer exists skips the export with the status
  reason `RegistryExportUnavailable` while the generation succeeds.
- **Transport.** `IngestTreeRequest` gains `registryExportProfile` (a non-secret id). The
  response echoes it, or carries `registryExportReason` (`RegistryExportQueueFull` or
  `RegistryExportDisabled`) when the ledger could not queue it. No credential crosses the ingest
  channel.
- **Push.** After the local publish, model-manager records a pending export in its ledger (keyed by
  digest, profile, and repository; protected from GC while `Pending`) and answers the ingest
  request immediately; the push runs outside the request using
  `github.com/google/go-containerregistry/pkg/v1/remote` behind a policy `http.RoundTripper`. The
  image is standard OCI 1.1: one deterministic layer (zeroed tar mtime), a minimal config, and the
  annotations `ai.gpustack.manifest.digest`, `ai.gpustack.manifest.kind`,
  `ai.gpustack.namespace`, `ai.gpustack.forger`, `ai.gpustack.role`, `ai.gpustack.generation`, and
  `org.opencontainers.image.created`; referenced by digest and tagged with the digest hex. An
  uncertain push is reconciled by fetching the manifest by digest before any retry. The policy
  transport enforces HTTPS-only (at most five redirects, never plain `http`), scopes credentials to
  the configured registry host plus `allowedAuthHosts`, treats foreign-host 401/403 (expired
  pre-signed URLs) as retryable `RegistryUnavailable`, and scrubs credentials and URL queries from
  logs.
- **Reporting.** `NodeModelStore.status.registryExports[]` records `{ digest, kind: Kernel | ForgeState,
  profile, repository, state: Pending | Pushed | Failed, reason, pushedAt }` (cluster-admin-scoped
  status). The forger and the kernel artifact write nothing about the export, so each status keeps
  one writer. A failed export never fails a generation. Consumers that want a registry-backed
  artifact use the existing `image` source on a new `ModelKernelArtifact`; that source needs the
  ImageVolume feature (Kubernetes 1.35 and later).
- Acceptance: an integration test with a registry double covers the push, the annotations, the
  uncertain-push reconciliation, a missing profile, and a failed push that leaves the generation
  successful; a test proves that the ingest request and every log line contain no credential and
  that no ingest call turns off TLS verification for this feature; a webhook test rejects an
  unknown placeholder and a profile id that is syntactically invalid.

#### F6. Decisions recorded

- **No PVC-backed sandbox state.** A PVC pins the sandbox to one node through volume node
  affinity, needs ownership rules for orphans, and cannot change its `StorageClass`; the data
  fits an artifact and the operator's forge state lives in CRs. `ReadWriteOncePod` would solve
  only the overlap case and is not the reason for the rejection. Campaign continuity rides on
  F4.
- **Bucket dispatch stays inside the kernel module.** The loader already groups overrides per
  key by const axes such as `hidden_size`, compares the input shape on each call, and falls back
  to the stock operator outside the custom op
  ([kernel_loader.py](../engine-sentinel/python/gpustack_engine_sentinel/kernel_loader.py)).
  Buckets over variable axes such as `num_tokens` are the missing piece, and a module that
  selects a specialized kernel by shape adds one comparison and no schema change. Loader-level
  buckets need a manifest version or a minimum reader version and a source for the axis-to-
  dimension mapping. Reopen when a key needs more buckets than one module can hold cleanly, or
  when a measured dispatch overhead appears.
- **No `CAP_PERFMON` in the sandbox.** The capability is not in the Kubernetes `baseline` Pod
  Security Admission allowlist, and with a non-root user and `allowPrivilegeEscalation: false`
  it never enters the effective set. Profiling of the running kernel belongs to the runner's
  harness: CUPTI activity tracing through `torch.profiler` on NVIDIA needs no capability, while
  NVIDIA hardware counters depend on a driver setting and `CAP_SYS_ADMIN`; AMD and Ascend use
  `roctracer` and `msprof` instead. The Probing phase already supplies per-call GPU time share
  for kernel selection ([probe.py](../engine-sentinel/python/gpustack_engine_sentinel/probe.py)).
- **No version or kind echo on the ingest response.** An `apiVersion: 2` and kind echo existed
  only to detect a worker and a model-manager of different releases, and the operator does not
  support that skew: the request's `kind` and the strict decoder suffice. Rejected.
- **No diagnostics channel in phase 1.** The verifier writes `verification-report.json` into an
  `emptyDir` that the worker deletes with the Pod; the worker reads the runner container's
  termination message, which F1 now makes meaningful. Reopen with a bounded summary in the
  verifier's `terminationMessagePath` (4 KiB) if operators need per-entry verifier reasons.

### Notes / Constraints / Caveats

- Known ceilings, each with a `shortcut:` marker in code: the export ledger holds 256 records
  and evicts the oldest `Pushed` record first (then `Failed`); `ForgeState` shares the 1024-file
  cap (`MaxFiles`) with kernel trees, so multi-file campaign snapshots (such as Loopwright
  `campaign-snapshot.v1`) are packed into one deterministic archive by the runner adapter;
  `status.models[]` holds at most 256 trees and prioritizes `Kernel` and `ForgeState` above
  unpinned `Model` trees; the export retry scanner ticks every `30s` and runs one push at a time
  per node; in-memory generation-message prefix clauses do not survive a worker restart (Events and
  `forgeStateRef` remain durable); and the state-artifact reconciler duplicates the kernel
  artifact's pinned-condition logic until a third caller justifies one helper.
- The runner image must match the request's manufacturer and architecture; the webhook cannot
  verify that, so the runner must (exit `3`), and F1 turns that into `RunnerMisconfigured`.
- The runner emits only entries that passed its own check, because the verifier and ingest
  require every emitted entry to pass; there is no partial success.
- The verifier runs in the engine image, not the runner image. A forged Triton kernel compiles
  there at first call; the runner and engine images should agree on torch and Triton versions for
  measurement fidelity, and the verifier stays the authority
  ([forge_verifier.py](../engine-sentinel/python/gpustack_engine_sentinel/forge_verifier.py)).
- Phase 2 API additions are new objects and new optional fields; the kernel artifact's schema and
  the existing ingest default do not change.

### Boundaries

- **Always:** keep the output schema and the verifier untouched; keep `GPUSTACK_FORGE_`
  operator-owned and always inject the state variable when its field is present; make every new
  storage path opt-in and compatible with an air-gapped cluster that runs its own registry; pin
  only what a status field references; ingest the state tree before any sandbox cleanup.
- **Ask first:** any CRD or field (F4, F5), any RBAC grant for model-manager, any change to ingest
  decoding, any change to the e2e gate list.
- **Never:** mount a PVC into a `ForgeSandbox`; add a capability or a host path to the sandbox;
  let the runner write `verification-report.json`; send a registry credential over the ingest
  channel or disable TLS verification for it; weaken the kernel artifact's schema for the state
  kind; run a state service for the forger.

### Risks and Mitigations

- The runner image and the engine image measure differently → the verifier decides; the guide
  tells operators to build the runner from the engine's base or pin the same torch and Triton.
- The model provider is unreachable from the forger namespace → the runner exits non-zero with
  its reason; F1 shows it in the status. Tracked as an open question.
- The verifier overruns the half of the deadline it owns → the Pod deadline ends the generation
  as `SandboxTimeout` today; the trimming rule keeps the runner inside its half and is logged.
- A misconfigured runner burns a GPU every cooldown → F1 pauses forging until the fingerprint
  changes.
- A worker crash between the state ingest and the kernel ingest → the state ingest is idempotent
  by digest and recorded before the kernel ingest; cleanup never precedes the state ingest.
- A newer worker meets an older model-manager → not handled: the two ship and upgrade together.
  An older server that drops `kind` runs the kernel path on a state tree and fails at the
  verification-report check, so the failure is visible as a refused ingest, not detected.
- A registry push ends in an unknown outcome → reconcile by digest before any retry; the
  generation never depends on the push.
- An `s3fs`-backed store corrupts a publish → rejected as a backing store; any object-store
  support is a replica behind the local CAS and is tracked as an open question.

## Design Details

### Commands

Environment: unit tests and lint run on the developer machine (macOS arm64, Go 1.27;
`go test ./pkg/modelforger/...` passes there in under a minute). CI runs `make generate && make
deps && make lint && make build` and `RACE=false make test` on linux/amd64 and linux/arm64. The
e2e case needs a kind cluster and auto-skips its legs when its inputs are absent; no remote host
is required for phase 1.

```sh
make generate                 # CRD and client codegen; required after any api/ change (T5, T6)
make deps
make lint
make lint docs
make lint agents-shell
make test                     # go test ./... with -race -shuffle=on; RACE=false make test in CI
go test ./pkg/modelforger/... ./pkg/worker/controllers/worker/... ./pkg/modelmanager/...
go test ./pkg/worker/webhooks/... ./pkg/modelstore/... ./api/...
bash .agents/skills/gpustack-operator-e2e/cases/case-38.sh <namespace>   # legs auto-skip
```

### Project Structure

```text
docs/README.md                                               # T1 lists this spec under Model Deployment Specs
docs/modules/model-deployment/forger.md                      # F1 runner example and contract; F4/F5 user guide
docs/reference/model-deployment-forger-internals.md          # F1 exit codes, F2 timeout rule, F4/F5 internals
docs/reference/settings.md                                   # F1 allowed runner prefixes
pkg/worker/webhooks/worker/model_deployment_forger_docs_test.go  # F1 reads the guide's YAML block and validates it
pkg/worker/controllers/worker/model_deployment_forger_phases.go  # F1 exit-code outcomes, F2 timeout and trimming, F4 state ingest
pkg/worker/controllers/worker/model_deployment_forger_test.go
pkg/modelforger/sandbox.go                                   # F1 termination message policy; F4 state volume
pkg/modelforger/testdata/golden-output/                      # F3 golden fixture (+ README with provenance)
pkg/modelforger/golden_output_fixture_test.go                # F3 schema validation
pkg/modelmanager/ingest/ingest_test.go                       # F3 ingest acceptance of the fixture; F4 kind; F5 export queueing
.agents/skills/gpustack-operator-e2e/cases/case-38.sh        # F3 Leg B inputs and captures; T11 Leg A Part 2 extension
api/worker/v1alpha1/model_deployment_forger_state_artifact.go                  # F4 new CRD
api/worker/v1alpha1/model_deployment_forger.go               # F4 stateOutput, forgeStateRef; F5 registryExport
api/worker/v1alpha1/node_model_store.go                      # F5 registryExport profiles and status
api/worker/v1/**, gen/**                                     # generated proxies and clients (make generate)
pkg/worker/webhooks/worker/model_deployment_forger.go         # F4/F5 field validation
pkg/worker/webhooks/worker/model_deployment_forger_state_artifact.go            # F4 worker-only source
pkg/modelstore/config.go                                     # F4/F5 IngestTreeRequest and response fields; artifact kinds
pkg/modelmanager/ingest/ingest.go                            # F4 kind branch and strict decode; F5 export queueing
pkg/modelmanager/registryexport/**                           # F5 OCI push client, queue, digest reconciliation
pkg/modelmanager/store/store.go                              # F4 marker kind ForgeState
pkg/modelmanager/driver/authorize.go                         # F4 kind matrix
pkg/modelmanager/peer/server.go                              # F4 replication of the new kind
pkg/worker/controllers/worker/model_deployment_forger.go     # F4 state ingest on runner termination, pin, mount, prune
pkg/worker/controllers/worker/model_deployment_artifact.go   # F4 CSI volume for the previous state
pkg/worker/controllers/worker/model_deployment_forger_state_artifact.go        # F4 status resolution
pkg/worker/controllers/worker/node_model_store_pins.go       # F4 pin of the referenced state artifact
pkg/modelmanager/forger_pipeline_test.go                     # T11 node-a/node-b pipeline for both kinds and the export
```

### Code Style

Go follows the repository conventions; the per-kernel budget is a pure function with a table
test:

```go
// forgeRunnerBudget halves the Pod deadline; the other half covers the verifier, hold, ingest, and queueing.
func forgeRunnerBudget(deadlineSeconds int32) int32 {
	return deadlineSeconds / 2
}

// effectiveForgeKeys returns the keys the runner may forge and the per-key timeout, so that n*perKey never exceeds the budget.
func effectiveForgeKeys(keys []string, maxPerGeneration, deadlineSeconds int32) (kept []string, perKeySeconds int32) {
	budget := forgeRunnerBudget(deadlineSeconds)
	maxKeys := max(int32(1), budget/60)
	n := min(int32(len(keys)), maxPerGeneration, maxKeys)
	if n == 0 {
		return nil, 0
	}
	return keys[:n], budget / n
}
```

### Implementation Plan

Phase 1 is T1 to T4 and is independent of the Loopwright and runner work. Phase 2 is T5 to
T11 and may land before a runner writes a state output; it is inert until then. T1, T2, and
T5 have disjoint `Owns:` and start together. T3 shares two files with T2, and T6 shares the
generated `api/` and `gen/` outputs with T5, so T3 follows T2 and T6 follows T5.

- [x] **T1 · Runner contract in the guide, checked by a docs-example test**
      Blocked by: None
      Owns: `docs/modules/model-deployment/forger.md`, `docs/reference/settings.md`, `docs/README.md`, `pkg/worker/webhooks/worker/model_deployment_forger_docs_test.go`
      Acceptance: the guide shows the placeholder runner image, command, settings shape, the operator-injected variables, the reserved prefix, the exit-code table, the termination-log rule, the fingerprint rule, and the Pod assumptions; the settings page shows the placeholder runner's registry prefix; this spec is in the Model Deployment Specs list; a test in the webhook package extracts the guide's `kind: ModelDeploymentForger` block, decodes it, and passes it through `Default` and `ValidateCreate` with the allowed prefix enabled; `make lint docs` passes.
      Verify: `go test ./pkg/worker/webhooks/... && make lint docs`
- [x] **T2 · Per-kernel timeout and key trimming**
      Blocked by: None
      Owns: `pkg/worker/controllers/worker/model_deployment_forger_phases.go`, `pkg/worker/controllers/worker/model_deployment_forger_test.go`, `docs/reference/model-deployment-forger-internals.md`
      Acceptance: the request built in the Forging phase carries the trimmed keys and `perKernelTimeoutSeconds` from the F2 rule; the table test covers the F2 grid and asserts `n × perKey ≤ budget`; the trimmed count is logged on the generation; the internals page states the rule.
      Verify: `go test ./pkg/worker/controllers/worker/...`
- [x] **T3 · Exit-code semantics and the termination message**
      Blocked by: None
      Owns: `pkg/modelforger/sandbox.go`, `pkg/modelforger/sandbox_test.go`, `pkg/worker/controllers/worker/model_deployment_forger_phases.go`, `pkg/worker/controllers/worker/model_deployment_forger_test.go`
      Gate: review
      Acceptance: the runner container sets `terminationMessagePolicy: FallbackToLogsOnError`; exit `1` records `Skipped` with `RunnerNoKernel`; exit `2` and `3` record `RunnerFailed` with the termination message and set `RunnerMisconfigured`, after which no sandbox is created until the runner fingerprint changes; exit `7` records `RunnerFailed` and the next pass retries after the cooldown; tests cover each exit and the pause release.
      Verify: `go test ./pkg/modelforger/... ./pkg/worker/controllers/worker/...`
- [x] **T4 · Golden output fixture and Leg B inputs**
      Blocked by: T2
      Owns: `pkg/modelforger/testdata/golden-output/**`, `pkg/modelforger/golden_output_fixture_test.go`, `pkg/modelmanager/ingest/ingest_test.go`, `.agents/skills/gpustack-operator-e2e/cases/case-38.sh`
      Acceptance: the fixture with its provenance README passes the schema validators and the ingest acceptance rules; Leg B takes the F3 inputs, skips when the token Secret or model is missing, captures the input ConfigMap before cleanup, and asserts `perKernelTimeoutSeconds`, the key count, and the injected variables; `make lint agents-shell` passes.
      Verify: `go test ./pkg/modelforger/... ./pkg/modelmanager/... && make lint agents-shell`
- [x] **T5 · API and webhooks: `ModelDeploymentForgerStateArtifact`, forger fields (phase 2)**
      Blocked by: None
      Owns: `api/worker/v1alpha1/model_deployment_forger_state_artifact.go`, `api/worker/v1alpha1/model_deployment_forger.go`, `api/worker/v1/**`, `gen/**`, `pkg/worker/webhooks/worker/model_deployment_forger.go`, `pkg/worker/webhooks/worker/model_deployment_forger_test.go`, `pkg/worker/webhooks/worker/model_deployment_forger_state_artifact.go`, `pkg/worker/webhooks/worker/model_deployment_forger_state_artifact_test.go`, `api/worker/v1alpha1/model_deployment_forger_state_artifact_test.go`, `pkg/worker/webhooks/setup.go` (one registration line), `pkg/worker/extensionapis/worker/model_deployment_forger_state_artifact.go`, `pkg/worker/extensionapis/worker/model_deployment_forger_state_artifact_test.go`, `pkg/worker/extensionapis/setup.go` (one registration line)
      Gate: review
      Acceptance: the CRD with its markers and OpenAPI comments; `spec.sandbox.stateOutput` and `spec.sandbox.registryExport`, `status.roles[].forgeStateRef`; `make generate` is clean; webhooks enforce the worker-only `nodeStore` source and immutable spec of the new object and the F4 limits; `api/` and webhook tests pass.
      Verify: `make generate && make lint && go test ./api/... ./pkg/worker/webhooks/...`
- [x] **T6 · API and webhooks: `NodeModelStore` registry export (phase 2)**
      Blocked by: None
      Owns: `api/worker/v1alpha1/node_model_store.go`, `api/worker/v1/**`, `gen/**`, `pkg/worker/webhooks/worker/node_model_store*.go`
      Gate: review
      Acceptance: `spec.registryExport.profiles[]` and `status.registryExports[]` exist with validation of the placeholder set and the required CA bundle; `make generate` is clean; webhook tests pass.
      Verify: `make generate && make lint && go test ./api/... ./pkg/worker/webhooks/...`
- [x] **T7 · Sandbox state output volume (phase 2)**
      Blocked by: T5
      Owns: `pkg/modelforger/sandbox.go`, `pkg/modelforger/sandbox_test.go`
      Acceptance: an enabled `stateOutput` adds the second `emptyDir` with its limit, mounts it at `/var/run/gpustack/forge/state` writable for the runner only, and injects `GPUSTACK_FORGE_STATE_DIR`; a present but disabled `stateOutput` injects the variable with an empty value; an absent field yields the Pod spec of today.
      Verify: `go test ./pkg/modelforger/...`
- [x] **T8 · model-manager: kind, marker, replication, authorization, and export queue (phase 2)**
      Blocked by: T6
      Owns: `pkg/modelstore/config.go`, `pkg/modelmanager/ingest/ingest.go`, `pkg/modelmanager/ingest/ingest_test.go`, `pkg/modelmanager/store/store.go`, `pkg/modelmanager/driver/authorize.go`, `pkg/modelmanager/peer/server.go`, `pkg/modelmanager/registryexport/**`
      Gate: review
      Acceptance: strict request decoding; `kind` with the kernel default; the `forgeState` branch verifies `snapshot-manifest.json` and publishes `Kind: "ForgeState"`; Peer Sync replicates it; the authorizer enforces the kind matrix; a `registryExportProfile` in the request records a pending export and the asynchronous push produces the OCI image with the F5 annotations, reconciles by digest, and updates `status.registryExports[]`; the credential appears in no log line and no persisted record.
      Verify: `go test ./pkg/modelstore/... ./pkg/modelmanager/...`
- [x] **T9 · worker: state ingest, artifact, pin, mount, and prune (phase 2)**
      Blocked by: T5, T7, T8
      Owns: `pkg/worker/controllers/worker/model_deployment_forger_phases.go`, `pkg/worker/controllers/worker/model_deployment_forger.go`, `pkg/worker/controllers/worker/model_deployment_forger_test.go`, `pkg/worker/controllers/worker/model_deployment_artifact.go`, `pkg/worker/controllers/worker/model_deployment_forger_state_artifact.go`, `pkg/worker/controllers/worker/node_model_store_pins.go`
      Gate: review
      Acceptance: the state tree is ingested when the runner terminates, before verification and before any cleanup; `forgeStateRef` is recorded; the artifact status resolves; the referenced artifact is pinned and pruned by the F4 rules; the next sandbox gets the read-only mount only under the F4 node condition, otherwise `ForgeStateUnavailable`; `registryExportProfile` is passed and a missing profile records `RegistryExportUnavailable`; tests cover the crash-resume path, the kernel-fails-verdict path, pruning, pins, and the mount decision.
      Verify: `go test ./pkg/worker/controllers/worker/...`
- [x] **T10 · Registry export guides (phase 2)**
      Blocked by: T6, T8
      Owns: `docs/reference/settings.md`, `docs/modules/model-deployment/forger.md`
      Acceptance: the profile model, the RBAC grant, the CA bundle requirement, the per-forger opt-in, and the status fields are documented.
      Verify: `make lint docs`
- [x] **T11 · Phase 2 pipeline tests and e2e extension (phase 2)**
      Blocked by: T4, T8, T9
      Owns: `pkg/modelmanager/forger_pipeline_test.go`, `.agents/skills/gpustack-operator-e2e/cases/case-38.sh`
      Acceptance: the pipeline test runs node-a ingest of both kinds, Peer Sync to node-b, the authorizer matrix, the mount attributes, and the export against the registry double including one dropped response; Leg A Part 2 uses a stub runner that writes both outputs and asserts two artifacts, the status reference, and unchanged canary and rollback behavior.
      Verify: `go test ./pkg/modelmanager/... && make lint agents-shell`

### Test Plan

- [x] The owners of the involved components may require updates to existing tests to make this code
solid enough prior to committing the changes necessary to implement this enhancement.

#### Prerequisite testing updates

- A golden output fixture under `pkg/modelforger/testdata/golden-output/`, synthetic until
  a runner's first release (see F3), with a README that states its provenance.
- A stub ForgeSandbox runner script for the e2e Leg A Part 2 extension that writes a kernel tree
  and a state tree with `snapshot-manifest.json`, and a second one that exits `1`, `2`, and `3`.
- An OCI distribution registry double for the model-manager tests (`httptest` server that
  accepts HEAD/GET/PUT of manifests and blobs and can be told to drop a response).
- The webhook test setup from `model_deployment_forger_test.go` is reused by the docs-example
  test, which lives in the webhook package.

#### Unit tests

`make test` reports coverage to `.dist/test/coverage.out`; the repository sets no per-package
threshold. Every new function and every new validation branch has a named test.

- `pkg/worker/webhooks/worker`: phase 1 - `model_deployment_forger_docs_test.go`; phase 2 -
  `model_deployment_forger_state_artifact_test.go` (worker-only source, immutable spec),
  `model_deployment_forger_test.go` additions (stateOutput limits, registryExport syntax),
  `node_model_store` webhook tests (profile placeholders, CA bundle).
- `pkg/worker/controllers/worker`: phase 1 - `model_deployment_forger_test.go` additions for
  the F2 table and the four exit codes with the `RunnerMisconfigured` pause and release; phase 2
  - state ingest on runner termination, `forgeStateRef`, crash-resume,
  kernel-fails-verdict, pin and prune rules, mount decision, `RegistryExportUnavailable`.
- `pkg/modelforger`: phase 1 - `golden_output_fixture_test.go`, `sandbox_test.go` addition for
  the termination message policy; phase 2 - `sandbox_test.go` additions for the state volume and
  the always-injected state variable.
- `pkg/modelmanager/ingest`: phase 2 - strict decode, kind default, `forgeState`
  manifest verification and refusals, export queueing.
- `pkg/modelmanager/registryexport`: phase 2 - image layout and annotations, push, digest
  reconciliation before retry, failed push reporting, credential never logged.
- `pkg/modelmanager/driver`, `peer`, `store`: phase 2 - the kind matrix, replication of the new
  kind, marker kind.
- `pkg/modelstore`: phase 2 - request and response field validation.

#### Integration tests

- `forger_pipeline_test.go` (node-a and node-b): ingest both kinds on node-a,
  replicate the state artifact to node-b through Peer Sync, resolve the mount attributes through
  the authorizer, and export both trees to the registry double, including one push whose
  response is dropped after the write.
- Reconciler integration (the existing reconciler harness): a generation whose runner writes
  state and whose kernel fails verification publishes the state artifact and records
  `forgeStateRef`; a worker restart between the state ingest and the kernel ingest resumes with
  one `ForgeStatePublished`; the next sandbox spec carries the read-only mount only under the
  node condition.

#### e2e tests

- `case-38.sh` Leg A Part 2 (Kind, CPU mock device manager, the stub runners): exit `1`
  records `Skipped` and exit `2` sets `RunnerMisconfigured` and stops creating sandboxes until the
  spec changes, on the default mock image. The state-writing stub needs `runnerMode: External`,
  whose verifier runs the engine image's `forge_verifier` and needs torch, so that leg runs only
  when `E2E_C38_STUB_IMAGE` names a python-and-torch image and records SKIP otherwise; it yields
  two artifacts and the status reference; canary and rollback are unchanged because the existing
  rollback leg keeps passing on the same code paths.
- `case-38.sh` Leg B (live GPU): a real runner's CUDA image with the F3 inputs and the ConfigMap and
  environment assertions; skips as today when its inputs are absent. The registry export against
  a cluster-local registry is not exercised by Leg B in this build; the export is covered by the
  Go pipeline test against a registry double, and a live check needs registry inputs the case
  does not define yet.

## Alternatives

- **PVC for sandbox state.** Rejected in F6: volume lifecycle and node affinity for data that
  fits an artifact.
- **A `kind` field on `ModelKernelArtifact` for the state.** The object's schema requires kernel
  keys and a dispatch manifest digest, its spec is immutable, and its retention, pins, and
  controller assume kernels. Weakening all of them for a sibling output costs more than a small
  dedicated object. Rejected.
- **A ConfigMap as forge memory.** Works below 1 MiB, but puts mutable data in etcd objects and
  duplicates what the artifacts and the status already carry. Rejected.
- **A state service (PostgreSQL, Redis, object store API) for the forger.** The worker has no
  database client; the Kubernetes API is its only strongly consistent store and model-manager is
  its only data plane. Rejected until several forgers must mutate one state concurrently.
- **Passing the registry credential inside the ingest request.** The ingest call is cross-node
  HTTPS that can fall back to unverified TLS and has no scrubbing; a write credential there is a
  leak. Rejected; model-manager reads the Secret itself.
- **Switching the artifact source to the pushed image.** The spec is immutable and exactly one
  source is allowed. Rejected; the registry holds a replica and consumers import it as a new
  artifact.
- **A cluster default export profile.** Turns a cluster-wide switch into a per-forger behavior
  the forger never asked for. Rejected; omitted means no export.
- **Bucket dispatch in the loader.** Rejected in F6 with reopen triggers.
- **`CAP_PERFMON` profiling in the sandbox.** Infeasible under restricted Pod Security; CUPTI
  inside the harness needs no capability.
- **Accumulating campaign history as OCI layers.** Appending a layer is a read-modify-write of
  an immutable manifest, needs a compare-and-swap the registry does not offer, and grows the
  layer count without bound. One artifact per generation with a `parentDigest` is enough.
- **Shipping SQLite pages or write-ahead logs to object storage.** Raw pages couple to the
  SQLite version and bypass Loopwright's verified bundle format. Rejected.
- **Editing `NodeModelStore.spec.registryExport` directly per node.** The public
  `worker.gpustack.ai/v1` proxy for `NodeModelStore` is intentionally read-only plus delete-only
  (for GC), and per-node manual edits drift across autoscaled pools. Rejected; profiles live on
  `ModelStore.spec.registryExport` and propagate to matched `NodeModelStore` objects.
- **Hand-written OCI Distribution HTTP push client.** `github.com/google/go-containerregistry` is
  already a direct dependency; a hand-written client duplicated protocol edge cases (Bearer
  `pull`-to-`pull,push` scope upgrades, `Content-Range`, presigned query preservation, OCI 1.1
  manifest schema). Rejected; use `go-containerregistry/pkg/v1/remote` behind a policy
  `http.RoundTripper`.
- **Unscoped operator-namespace Secret `get` RBAC for `model-manager`.** Exposes control-plane TLS
  private keys (`worker-cert`, `model-transfer-*-cert`) and Helm release Secrets to every
  privileged node plugin even when registry export is unused. Rejected; gate behind the opt-in
  `modelManager.registryExport.secretNames` values list rendered into RBAC `resourceNames`.
- **Coupling operator `ingest` to Loopwright's `campaign-snapshot.v1` (`manifest.json`) or raising
  `MaxFiles` for loose blob trees.** Keeps operator generic and prevents 1000+ small-file Peer
  Sync listing amplification. Rejected; `gpustack-operator` keeps `snapshot-manifest.json`
  (`gpustack-forge-snapshot/v1`) and `MaxFiles = 1024`, while the runner adapter packs loose
  Loopwright snapshots into one deterministic archive streamed in 64 KiB chunks.
- **Running `bubblewrap` / user namespaces (`native_os`) inside `ForgeSandbox`.** Verified blocked
  by Kubernetes `restricted` Pod Security Admission (`RuntimeDefault` seccomp returns `EPERM` on
  `CLONE_NEWUSER`). Rejected; in-Pod execution uses Loopwright's `command.v1 (direct)` + `exec`
  role adapter inside the Pod boundary.
- **Using Kubernetes native sidecars (`initContainer.restartPolicy: Always`) to keep `forge-state`
  alive.** Unsupported on Kubernetes 1.23–1.27 in this operator's support matrix. Rejected in favor
  of the `gpustack-step-v1` step wrapper plus 0-GPU `forge-hold`, which works across Kubernetes
  1.23–1.36.
- **Requiring a shared HMAC receipt secret for direct-mode state import.** When a runner uses
  in-Pod `command.v1 (direct)` without external signed hardware receipts, content-addressed
  `manifestDigest` plus read-only CSI mount already guarantees tamper-evident cross-generation
  state continuity. Rejected as mandatory; HMAC secret injection stays opt-in via `runner.envFrom`
  only if remote signed receipts are enabled.

## Open Questions

1. Does the cluster need an S3-backed NodeModelStore (local CAS plus object-store replica) in
   addition to registry export, and who owns that model-manager spec? Trigger: clusters without
   a registry, or a need to replicate model artifacts, not only forge outputs, across sites.
2. The egress policy of the forger namespace: is the model provider reachable, and through which
   egress gateway?
3. Should vendor runner images be pinned per engine release in the guide, and if so, where does
   the compatibility table live?
4. When a future runner adapter (such as `forgevo`) orchestrates Loopwright campaigns, should it
   compose Managed Controller `loopwright run` + `@loopwright/evolution` snapshot APIs directly, or
   also bridge `loopwright evolve` CLI to Managed Controller?
