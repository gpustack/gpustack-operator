# Spec: ModelDeploymentForger: the forgevo runner contract, sandbox outputs, and storage backends

Status: Specified
Type: Feature

- **Related Specs**: [2026-11-25-model-deployment-forger.md](2026-11-25-model-deployment-forger.md) · [2026-09-25-node-model-store.md](2026-09-25-node-model-store.md) · [2026-09-27-model-peer-sync.md](2026-09-27-model-peer-sync.md) · [2026-09-25-model-artifact.md](2026-09-25-model-artifact.md) · [2026-11-24-cpu-mock-device-manager-and-e2e-consolidation.md](2026-11-24-cpu-mock-device-manager-and-e2e-consolidation.md)

## Summary

Adopt forgevo (the `gpustack/forgevo` project) as the External `ForgeSandbox` runner and close the
gaps that the closed loop leaves for a real runner. In phase 1 the operator pins the runner
contract in its guides and tests, fills `ForgeRequest.perKernelTimeoutSeconds` so a runner can
budget several kernels inside one Pod deadline, and adds an external-runner leg to the forger
e2e case. In phase 2 the operator learns to publish sandbox outputs other than the kernel tree
(campaign snapshots) as content-addressed artifacts and to mount them read-only into the next
generation, and it adds an opt-in path to make those outputs durable and distributable outside
the node set: OCI materialization into the cluster registry, configured by an operator setting
that owns the endpoint and the credential, with forgers selecting a profile by id. The spec also
records, with reasons, the designs it rejects so they do
not return: PVC-backed sandbox state, bucket dispatch in the kernel loader, and `CAP_PERFMON`
profiling.

## Motivation

### Goals

1. **G1 · A real runner in the guide.** The user guide names an image, a command, and a
   credential shape that exist, and admission accepts them.
2. **G2 · Bounded kernels.** The operator tells the runner how long one kernel may take, derived
   from the Pod deadline and the number of requested kernels.
3. **G3 · Outputs beyond kernels.** A generation can publish a second immutable output next to
   the kernel tree, and the next generation can read it, with no new state service and no
   volume lifecycle.
4. **G4 · Storage is a backend decision.** Durability and distribution of sandbox outputs are
   properties of NodeModelStore and the cluster's storage, not of the forger.
5. **G5 · Decisions that stick.** Rejected designs are recorded with the mechanism that rejects
   them and the trigger that would reopen them.

### Non-Goals

- Any change to `gpustack-forge-dispatch/v1`, `gpustack-forge-verification/v1`, the input
  ConfigMap layout, or the `forge-verifier` container in phase 1.
- LLM or agent logic in the operator. The runner carries the agent.
- A PVC, a ConfigMap, or a database for cross-generation forge state.
- Bucket dispatch inside `kernel_loader.py`.
- A diagnostics channel from the verifier to the next generation.
- Changing how covered and quarantined keys are computed.

## Proposal

The operator keeps its role: decide **whether** and **which** kernel to forge from live
profiling, schedule one accelerator, verify independently, publish, promote, roll back. The
runner decides **how** to forge and carries the campaign. Anything the runner produces that must
outlive the Pod is published the way kernels already are: ingested into the seed node's
`NodeModelStore`, pinned, replicated by Peer Sync, mounted read-only by the next sandbox, and
referenced from the Forger status.

### User Stories

#### Story 1

As a platform engineer, I want to publish a forgevo image per vendor and allow its prefix, so
that inference operators can select it with one field.

#### Story 2

As an inference operator, I want the guide's example to work as written and `RunnerFailed` to
carry the runner's reason, so that I can operate a forger without reading forgevo's source.

#### Story 3

As a model-manager owner, I want sandbox outputs to be ordinary content-addressed artifacts,
so that durability, replication, and garbage collection follow the store's existing rules.

#### Story 4

As a kernel engineer, I want each generation's campaign snapshot available to the next
generation, so that the search improves across generations instead of restarting.

### Core Features & Acceptance Criteria

#### F1. Runner contract in the guides and in admission (phase 1)

- `docs/modules/model-deployment/forger.md` replaces the `loopwright-forger` example with the
  forgevo shape: `image: <registry>/forgevo:<vendor>-<version>`, `command: [forgevo]`,
  `args: [forge]`, `env: LOOPWRIGHT_MODEL`, `LOOPWRIGHT_PROVIDER_TOKEN` from a
  `secretKeyRef`, and `FORGEVO_LLM_BASE_URL`. The guide states the runner contract: the two
  operator-injected variables `GPUSTACK_FORGE_INPUT_DIR` and `GPUSTACK_FORGE_OUTPUT_DIR`, the
  reserved `GPUSTACK_FORGE_` prefix, the input files, the output files, and the exit codes
  (`0` at least one kernel emitted, `1` no kernel passed, `2` invalid input, `3` vendor
  mismatch). It states the Pod assumptions: restricted security context, no Docker, egress only
  to the model provider.
- `docs/reference/model-deployment-forger-internals.md` adds the exit-code table and the
  runner-timeout rule to the sandbox contract section.
- The `forger-allowed-runner-image-prefixes` setting documentation
  ([value.go](../pkg/worker/settings/value.go),
  [model_deployment_forger.go](../pkg/worker/webhooks/worker/model_deployment_forger.go)) gains
  the forgevo registry prefix as its example.
- Acceptance: a Go test decodes the guide's YAML example into the CRD and passes it through
  the mutating and validating webhooks, following the golden YAML pattern in
  [model_deployment_golden_yaml_test.go](../pkg/worker/controllers/worker/model_deployment_golden_yaml_test.go).
  `make lint docs` passes. A test asserts that a runner `env` named with the reserved prefix is
  rejected at admission.

#### F2. `ForgeRequest.perKernelTimeoutSeconds` (phase 1)

- The operator sets the field when it builds the request in
  [model_deployment_forger_phases.go](../pkg/worker/controllers/worker/model_deployment_forger_phases.go).
  The field is never set today, so a runner cannot divide the Pod deadline.
- Rule: `perKernel = clamp(60, (activeDeadlineSeconds - reserveSeconds) / max(1,
  len(targetKernelKeys)), activeDeadlineSeconds)` with integer division and `reserveSeconds =
  300`. The reserve covers the verifier, the hold container, and ingest; it is a named constant
  with a comment that says so. The schema already accepts the field
  ([schema.go](../pkg/modelforger/schema.go)).
- Acceptance: a table-driven unit test covers one key, many keys, the minimum deadline, and the
  maximum deadline. The e2e case asserts the field in the captured input ConfigMap.

#### F3. External-runner e2e and a golden output fixture (phase 1)

- `case-38.sh` Leg B uses `FORGEVO_RUNNER_IMAGE` as the runner image when the variable is set,
  and keeps building the reference runner image otherwise
  ([case-38.sh](../.agents/skills/gpustack-operator-e2e/cases/case-38.sh),
  [_forge-runner.py](../.agents/skills/gpustack-operator-e2e/cases/_forge-runner.py)).
- A checked-in fixture `pkg/modelforger/testdata/forgevo-output/` holds one output tree produced
  by a forgevo release. Its README records the forgevo commit, the vendor image, and the
  command that produced it. A unit test validates it with `ValidateDispatchManifest`,
  `ValidateSolution`, `ValidateTrace`, and the output-tree file rules in
  [cmd.go](../pkg/modelforger/cmd.go). When forgevo changes its output, it refreshes the
  fixture in the same pull request that changes the operator's expectation.
- Acceptance: `make test` passes with the fixture test; Leg B passes with the forgevo CUDA image
  on a GPU runner when one is available and auto-skips otherwise, as it does today.

#### F4. Sandbox outputs beyond the kernel tree (phase 2)

Today the sandbox writes one tree, the kernel tree, into `forge-output`, and ingest accepts
only a tree with a passing verification report
([ingest.go](../pkg/modelmanager/ingest/ingest.go)). A campaign snapshot is a second,
independent output.

- `ModelDeploymentForgerSandboxSpec` gains `stateOutput: { enabled: bool, sizeLimit: Quantity }`
  (default disabled, limit 64 MiB..1 GiB, default 256 MiB). When enabled, the sandbox Pod gets a
  second `emptyDir` mounted at `/var/run/gpustack/forge/state`, writable by the runner only, and
  the operator injects `GPUSTACK_FORGE_STATE_DIR` next to the two existing variables in
  [sandbox.go](../pkg/modelforger/sandbox.go).
- `POST /ingest/v1/trees` gains `kind` (`kernel`, the default, or `forgeState`). `forgeState`
  accepts a tree of regular single-link files with a `snapshot-manifest.json` at its root that
  lists every member with digest and length; the server verifies the manifest and the tree and
  refuses anything else. The published entry carries `Kind: "ForgeState"` in
  `gpustack-manifest v1`.
- `ModelKernelArtifact.spec` gains `kind` (`Kernel`, the default, or `ForgeState`). A
  `ForgeState` artifact has no `compatibility.kernelKeys` requirement; the webhook validates
  per kind. `spec.source.nodeStore` is the only source for `ForgeState` in phase 2.
- `ModelDeploymentForgerRoleStatus` gains `forgeStateRef: { name, manifestDigest, generation }`.
  After a successful kernel ingest, the worker ingests the state tree, creates or updates the
  `ForgeState` artifact, pins it through `NodeModelStore.spec.pinned`
  ([gc.go](../pkg/modelmanager/gc/gc.go)), and records the reference.
- The next generation mounts the referenced artifact read-only at
  `/var/run/gpustack/forge/previous-state` through `model.csi.gpustack.ai`, with the same
  volume attributes the serving pods use for kernel artifacts
  ([driver.go](../pkg/modelmanager/driver/driver.go), [model_deployment_artifact.go](../pkg/worker/controllers/worker/model_deployment_artifact.go)).
  When no reference exists, the mount is absent and the runner starts cold.
- Retention: the state artifact of a generation is pruned with that generation's kernel
  artifact under `rollout.maxRetainedGenerations`. The artifact referenced by `forgeStateRef`
  is never pruned.
- Phase 2 lands after Loopwright's campaign snapshot export and import exist (the forgevo spec
  tracks the consumer). The operator side may land first; it is inert until a runner writes the
  state directory.
- Acceptance: an integration test runs a sandbox with a stub runner that writes both outputs,
  asserts two published entries with the right kinds, the status reference, the pin, and the
  read-only mount in the next sandbox Pod spec. A test proves that an enabled state output
  that the runner did not write does not fail the generation. A test proves the prune rule.

#### F5. OCI materialization of sandbox outputs into the cluster registry (phase 2)

The 2026-11-25 spec rejected registry push and Hugging Face upload for kernel delivery because
they break air-gapped clusters and push write credentials onto tenants. That constraint stands
for the default path. This feature is opt-in, keeps the default path intact, and treats the
registry as cluster infrastructure with operator-held credentials.

- **Push after local publish.** After a local publish, the seed node's model-manager also pushes
  the published tree as an OCI 1.1 image: one layer (the tree tar), a minimal config, and the
  annotations `ai.gpustack.manifest.digest`, `ai.gpustack.manifest.kind`, `ai.gpustack.forger`,
  `ai.gpustack.role`, and `ai.gpustack.generation`; referenced by digest and tagged with the
  digest hex. model-manager reconciles an uncertain push by fetching the manifest by digest
  before it retries. The worker records `status.registryRef` on the artifact and may set
  `spec.source.image` for consumers that pull by digest (the existing image source in
  [model_kernel_artifact.go](../api/worker/v1alpha1/model_kernel_artifact.go)).
- **Settings own endpoints and credentials; forgers only choose.** A new operator setting
  `forger-registry-export` holds `profiles[]` (`id`, `endpoint`, `repositoryPrefix`,
  `credentialSecretRef { name, key }`, optional `insecureSkipTLS`, default false) and
  `defaultProfileId`. The Secret lives in the operator namespace. The setting is enabled when at
  least one profile exists. `repositoryPrefix` may use the placeholders `{namespace}`, `{forger}`,
  `{role}`, and `{generation}`; setting admission rejects any other brace token. The webhook that
  validates settings lives beside [value.go](../pkg/worker/settings/value.go).
- **Per-forger selection, never per-forger secrets.** `ModelDeploymentForgerSandboxSpec` gains
  the optional `registryExportProfile` (a profile id). The webhook rejects an id that the
  setting does not define; an omitted id means `defaultProfileId` in the same way an omitted
  value means the default for every other sandbox field.
- **Transport of the credential.** At Publishing, the worker resolves the profile and reads the
  Secret it names, then passes `registryExport { endpoint, repositoryPrefix, credential }` inside
  `IngestTreeRequest` over the node-local authenticated ingest channel. model-manager holds the
  credential only for the push, never logs it, and gains no Secret read permission. The request
  body and the model-manager logs pass the secret scrubbing that ingest output already passes.
- **Why not a per-forger `secretKeyRef`.** The push is an operator effect with the operator
  identity, as `nodeStore` publication is. A tenant-supplied endpoint and credential would let a
  forger direct model-manager's network calls and choose the credential type. Per-forger secrets
  also multiply rotation and fail silently when one is missing.
- Acceptance: an integration test pushes a published tree to a registry double with the
  annotations and the digest reference, and proves that an uncertain push is reconciled by digest
  before retry. A webhook test rejects an unknown profile id and a prefix with an unknown
  placeholder. A test proves that a forger cannot supply an endpoint or a credential. A test
  proves that the credential appears in no log line and in no persisted request record.

#### F6. Decisions recorded

- **No PVC-backed sandbox state.** `ReadWriteOnce` is node scope, not Pod scope, and the worker
  deletes a sandbox asynchronously, so a terminating Pod can overlap its successor on one
  node ([model_deployment_forger.go](../pkg/worker/controllers/worker/model_deployment_forger.go)).
  A PVC pins the sandbox to one node through volume node affinity, needs ownership rules for
  orphans, and cannot change its `StorageClass`. The operator's forge state lives in the Forger
  status and in `ModelKernelArtifact` objects; campaign continuity rides on artifacts (F4).
- **Bucket dispatch stays inside the kernel module.** The loader imports one Python module per
  key and dispatches in Python on every call
  ([kernel_loader.py](../engine-sentinel/python/gpustack_engine_sentinel/kernel_loader.py)); a
  module that selects a specialized kernel by shape adds one tuple comparison and no schema
  change. Loader-level buckets need a manifest version or a minimum reader version (old loaders
  ignore unknown fields silently), a source for the axis-to-dimension mapping, and a fallback
  that a `torch.library.custom_op` body cannot reach. Reopen when a key needs more buckets
  than one module can hold cleanly, or when a measured dispatch overhead appears.
- **No `CAP_PERFMON` in the sandbox.** The capability is not in the Kubernetes `baseline` Pod
  Security Admission allowlist, and with a non-root user and `allowPrivilegeEscalation: false`
  it never enters the effective set. Profiling of the running kernel belongs to the runner's
  harness through CUPTI (`torch.profiler`), which needs no capability. The Probing phase
  already supplies per-call GPU time share for kernel selection
  ([probe.py](../engine-sentinel/python/gpustack_engine_sentinel/probe.py)).
- **No diagnostics channel in phase 1.** The verifier writes `verification-report.json` into an
  `emptyDir` that the worker deletes with the Pod; the worker reads the container's
  termination message. The runner's exit code and the Pod logs carry the reason. Reopen with a
  bounded summary in `terminationMessagePath` (4 KiB) if operators need per-entry verifier
  reasons in the Forger status.

### Notes / Constraints / Caveats

- The runner image must match the request's manufacturer and architecture; the webhook cannot
  verify that, so the runner must (forgevo exits `3`), and the operator records the exit code as
  `RunnerFailed` with the message.
- Changing `spec.sandbox.runner.image` or `args` changes the runner fingerprint and reopens
  covered keys for forging
  ([model_deployment_forger_phases.go](../pkg/worker/controllers/worker/model_deployment_forger_phases.go)).
  The guide says so next to the image field.
- The verifier runs in the engine image, not the runner image. A forged Triton kernel compiles
  there at first call; the runner and engine images should agree on torch and Triton versions for
  measurement fidelity, and the verifier stays the authority
  ([forge_verifier.py](../engine-sentinel/python/gpustack_engine_sentinel/forge_verifier.py)).
- Phase 2 API additions are additive optional fields with defaults; the `kind` enums default to
  today's behavior.

### Boundaries

- **Always:** keep the output schema and the verifier untouched in phase 1; keep
  `GPUSTACK_FORGE_` operator-owned; make every new storage path opt-in and compatible with an
  air-gapped cluster that runs its own registry; pin what a status field references.
- **Ask first:** any CRD field (F4, F5), any credential the worker or model-manager holds, any
  change to ingest validation, any change to the closure or e2e gate list.
- **Never:** mount a PVC into a `ForgeSandbox`; add a capability or a host path to the sandbox;
  let the runner write `verification-report.json`; push to a registry outside the cluster by
  default; run a state service for the forger.

### Risks and Mitigations

- The runner image and the engine image measure differently → the verifier decides; the guide
  tells operators to build the runner from the engine's base or pin the same torch and Triton.
- The model provider is unreachable from the forger namespace → `RunnerFailed` with the runner's
  message; the guide lists the egress requirement. Tracked as an open question.
- `perKernelTimeoutSeconds` is too small for many keys → the floor is 60 seconds and the
  operator caps keys per generation; the test table covers the extremes.
- A state artifact is pruned before the next generation reads it → `forgeStateRef` pins it; the
  prune test covers the overlap.
- A registry push ends in an unknown outcome → reconcile by digest before any retry; never
  replay blindly.
- An `s3fs`-backed store corrupts a publish → rejected as a backing store; any object-store
  support is a replica behind the local CAS and is tracked as an open question.

## Design Details

### Commands

```sh
make generate
make deps
make lint
make lint docs
make lint python
make test                      # go test ./... (RACE=false make test in CI)
go test ./pkg/modelforger/... ./pkg/worker/controllers/worker/... ./pkg/modelmanager/...
bash .agents/skills/gpustack-operator-e2e/cases/case-38.sh   # needs a cluster; legs auto-skip
```

### Project Structure

```text
docs/modules/model-deployment/forger.md                      # F1 runner example and contract
docs/reference/model-deployment-forger-internals.md          # F1 exit codes, F2 timeout rule
pkg/worker/controllers/worker/model_deployment_forger_phases.go  # F2 per-kernel timeout; F4 state ingest
pkg/modelforger/testdata/forgevo-output/                     # F3 golden fixture (+ README with provenance)
pkg/modelforger/cmd.go                                        # F3 fixture validation test lives beside it
api/worker/v1alpha1/model_deployment_forger.go                # F4 spec.sandbox.stateOutput, status.forgeStateRef
api/worker/v1alpha1/model_kernel_artifact.go                  # F4 spec.kind
pkg/modelforger/sandbox.go                                    # F4 state volume and GPUSTACK_FORGE_STATE_DIR
pkg/modelmanager/ingest/ingest.go                             # F4 kind: forgeState; F5 registryExport
pkg/modelstore/config.go                                      # F4/F5 IngestTreeRequest fields
pkg/worker/controllers/worker/model_deployment_forger.go      # F4 prune rule for state artifacts; F5 registryRef
pkg/worker/settings/value.go                                  # F5 forger-registry-export profiles
pkg/worker/webhooks/worker/model_deployment_forger.go          # F5 registryExportProfile validation
.agents/skills/gpustack-operator-e2e/cases/case-38.sh         # F3 FORGEVO_RUNNER_IMAGE
```

### Code Style

Go follows the repository conventions; the per-kernel timeout is a pure function with a table
test:

```go
// forgeReserveSeconds leaves time for forge-verifier, forge-hold, and ingest inside one Pod deadline.
const forgeReserveSeconds = 300

// effectivePerKernelTimeoutSeconds divides the remaining Pod deadline evenly across the requested keys.
func effectivePerKernelTimeoutSeconds(deadlineSeconds, keyCount int64) int64 {
	n := max(int64(1), keyCount)
	perKernel := (deadlineSeconds - forgeReserveSeconds) / n
	return min(max(perKernel, 60), deadlineSeconds)
}
```

### Implementation Plan

> TODO — completed by `my-plan`.

### Test Plan

> TODO — completed by `my-plan`.

## Alternatives

- **PVC for sandbox state.** Rejected in F6: volume lifecycle and node affinity for data that
  fits an artifact.
- **A ConfigMap as forge memory.** Works below 1 MiB, but puts mutable data in etcd objects and
  duplicates what the kernel artifact and the status already carry. Rejected.
- **A per-forger `secretKeyRef` for the registry push.** Lets a forger direct model-manager's
  network calls and choose the credential type, multiplies rotation, and fails silently when one
  secret is missing. Rejected in favor of setting-owned profiles with per-forger selection.
- **An S3-backed NodeModelStore (object-store replica, or `s3fs` as `CacheRoot`).** Attractive for
  durability of every artifact in the store, but a model-manager project that needs object
  storage not every cluster has. `s3fs` as the `CacheRoot` is rejected outright: the CAS publish
  relies on `rename` and `fsync` semantics it does not guarantee. Tracked as an open question for
  a model-manager spec.
- **A state service (PostgreSQL, Redis, object store API) for the forger.** The worker has no
  database client; the Kubernetes API is its only strongly consistent store and model-manager
  is its only data plane. Rejected until several forgers must mutate one state concurrently.
- **Bucket dispatch in the loader.** Rejected in F6 with reopen triggers.
- **`CAP_PERFMON` profiling in the sandbox.** Infeasible under restricted Pod Security; CUPTI
  inside the harness needs no capability.
- **Accumulating campaign history as OCI layers.** Appending a layer is a read-modify-write of
  an immutable manifest, needs a compare-and-swap the registry does not offer, and grows the
  layer count without bound. One artifact per generation with a `parentDigest` is enough.
- **Shipping SQLite pages or write-ahead logs to object storage.** Raw pages couple to the
  SQLite version and bypass Loopwright's verified bundle format. Rejected.

## Open Questions

1. Does the cluster need an S3-backed NodeModelStore (local CAS plus object-store replica) in
   addition to registry materialization, and who owns that model-manager spec? Trigger: clusters
   without a registry, or a need to replicate model artifacts, not only forge outputs, across
   sites.
2. The egress policy of the forger namespace: is the model provider reachable, and through which
   egress gateway?
3. Is a 4 KiB `terminationMessagePath` summary of verifier failures worth adding to the status,
   or do Pod logs suffice?
4. Should vendor runner images be pinned per engine release in the guide, and if so, where does
   the compatibility table live?
5. Should `ForgeState` be a `kind` on `ModelKernelArtifact` (this spec) or its own CRD?
