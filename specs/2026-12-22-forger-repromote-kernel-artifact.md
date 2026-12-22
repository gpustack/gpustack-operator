# Spec: ModelDeploymentForger Explicit Re-Promotion of Verified ModelKernelArtifacts

Status: Shipped
Type: Feature

- **Related Specs**: [2026-11-25-model-deployment-forger.md](2026-11-25-model-deployment-forger.md) · [2026-12-15-forger-live-observability-and-metrics.md](2026-12-15-forger-live-observability-and-metrics.md)

## Summary

Add first-class explicit re-promotion of an existing verified `ModelKernelArtifact` (`mkart`) to `ModelDeploymentForger` (`mdf`) without running a new `ForgeSandbox`. Classify rollback quarantine into `Hard` runtime faults and `Soft` environmental or SLO rollbacks through an additive `status.quarantineSeverity` field on `ModelKernelArtifact`. Keep `Soft`-quarantined artifacts pinned on their seed `NodeModelStore` while retained under `rollout.maxRetainedGenerations`, and let operators trigger re-promotion through a role-scoped `spec.roles[].promoteArtifact` request with observed progress in `status.roles[].lastPromoteRequest`. Re-promotion validates compatibility, ABI, topology, engine image digest, execution mode, and node cache residency, clears `Soft` quarantine, preserves `previousKernelArtifact` rollback safety, skips `ForgeSandbox`, and enters `PhasePromoting` through the full Canary readiness, dispatch-hit, and SLO non-regression gate without double-billing ForgeSandbox LLM usage.

## Motivation

In production serving on 4×H200 GPUs, `ModelDeploymentForger` spent approximately 29 minutes forging and independently verifying (`forge-verifier`) two winning CUDA kernels (`moe_grouped_gemm` at `1.142x` and `moe_fused_block` at `1.103x`) into a `ModelKernelArtifact`. During Canary rollout, the bundle executed 1.59M invocations with zero shape mismatches, zero runtime fallbacks, and a `+4.4%` real Goodput lift (`472.75` to `493.61` tok/s). A stale baseline defect triggered a false `CanarySLORegression` rollback.

Even though the verified `ModelKernelArtifact` and its `.cubin` bundle remained in `NodeModelStore`, the current controller leaves operators with no safe recovery path short of a full 30+ minute re-forge:

1. [`rollbackPromotion`](../pkg/worker/controllers/worker/model_deployment_forger_phases.go) sets `status.quarantined = true` unconditionally for every rollback reason, treating `CanarySLORegression` and `RolloutTimeout` the same as `KernelLoadError`, `UnsupportedKernelArtifact`, or `KernelNotDispatched`.
2. [`kernelArtifactRequiredNodes`](../pkg/worker/controllers/worker/node_model_store_pins.go) drops the `seedNode` pin as soon as `status.quarantined == true`, exposing soft-rolled-back `.cubin` trees to watermark garbage collection.
3. [`ModelKernelArtifactWebhook`](../pkg/worker/webhooks/worker/model_kernel_artifact_status.go) restricts `ModelKernelArtifact` status writes to the operator worker identity, and [`ModelDeploymentWebhook`](../pkg/worker/webhooks/worker/model_deployment.go) blocks manual edits to `ModelDeployment.spec.roles[].kernelArtifactRef` while a `ModelDeploymentForger` owns the binding lease.
4. Operators also have no direct way to promote a verified artifact produced in `Shadow` mode, reverted by `CanarySLOInconclusive`, or retained from an earlier generation without launching a new `ForgeSandbox`.

### Goals

- **Classify rollback quarantine severity (`Hard` vs `Soft`)**: Record `status.quarantineSeverity` (`Hard` or `Soft`) on `ModelKernelArtifact` whenever quarantine is set. Classify unknown or legacy reasons fail-closed as `Hard`, while inferring `Soft` for legacy artifacts quarantined solely for `CanarySLORegression` or `RolloutTimeout`.
- **Protect `Soft`-quarantined bundles from premature eviction**: Keep `seedNode` pins on `Soft`-quarantined artifacts while they remain within `rollout.maxRetainedGenerations`, and prune them beyond `maxRetainedGenerations` when unreferenced so pins never leak.
- **Provide a typed, idempotent, role-scoped re-promotion API**: Add optional `spec.roles[].promoteArtifact` (`name`, optional `requestID`) and `status.roles[].lastPromoteRequest` to `ModelDeploymentForger` (`v1alpha1` and `v1`), with zero breaking changes for existing manifests.
- **Skip `ForgeSandbox` while enforcing every runtime and Canary invariant**: Validate existence, quarantine severity (`Soft` or unquarantined only), `verifiedExecutionMode` (never `DevOnly` or `Unverified`), target deployment match, `Resolved=True`, ready node residency, Peer Sync availability, `spec.compatibility` (`engine`, normalized `engineVersion`, `manufacturer`, `architecture`, `kernelKeys`), `topology-digest`, and `engine-image-digest`. Clear `Soft` quarantine only after all checks pass, preserve `previousKernelArtifact`, and enter `PhasePromoting` through the full Canary readiness, dispatch-hit, and SLO non-regression gate.
- **Prevent Canary gate bypass and LLM usage double-billing**: Ensure active re-promotions in `PhasePromoting` never bypass [`evaluateReplacementSlotCanarySLOGate`](../pkg/worker/controllers/worker/model_deployment_kernel.go) due to prior terminal generation records, and never re-bill original ForgeSandbox token or cost annotations into `status.usage` or Prometheus LLM counters.
- **Expose clear observability**: Emit dedicated Kubernetes Events (`QuarantineCleared`, `RepromotionStarted`, `RepromotionRejected`) alongside existing promotion and rollback events, and export a low-cardinality `gpustack_forger_repromotions_total{result}` Prometheus counter.

### Non-Goals

- Automatically re-promoting `Soft`-quarantined, `CanarySLOInconclusive`, or `Shadow`-published artifacts without explicit operator intent.
- Allowing operators to override or clear `Hard` quarantine on `ModelKernelArtifact` or to write `ModelKernelArtifact.status` directly.
- Allowing manual edits to `ModelDeployment.spec.roles[].kernelArtifactRef` while bound to a `ModelDeploymentForger`.
- Mounting a prior `ModelKernelArtifact` as input into `ForgeSandbox` (warm-start evolution state remains the responsibility of `ModelDeploymentForgerStateArtifact`).
- Bypassing `rollout.sloGate` during re-promotion when `rollout.sloGate.enabled` is `true`.

## Proposal

Extend `ModelKernelArtifact` and `ModelDeploymentForger` with two additive, backward-compatible contracts:

1. **Quarantine Severity Classification (`ModelKernelArtifact.status.quarantineSeverity`)**:
   - `rollbackPromotion` writes `status.quarantined = true` and `status.quarantineSeverity = Hard | Soft`.
   - `status.quarantined` stays `true` for both severities. No serving Pod auto-mounts a `Soft`-quarantined artifact, and the automatic probe loop does not silently re-promote it.
   - `Hard` faults cover `KernelLoadError` (sentinel load errors, rank dispatch digest mismatch, Canary `runtime_fallbacks > 0`), `UnsupportedKernelArtifact`, `KernelNotDispatched`, `CanaryPodCrash` (new reason when a Canary Pod mounting the candidate bundle crashes before becoming Ready), `SourceLost`, `DigestMismatch`, `ArtifactMissing`, and any unknown reason.
   - `Soft` rollbacks cover `CanarySLORegression` and `RolloutTimeout` (when no Canary Pod mounting the candidate bundle crashed).
   - `CanarySLOInconclusive` keeps its existing non-quarantining revert path.

2. **Explicit Role Re-Promotion (`ModelDeploymentForger.spec.roles[].promoteArtifact` + `status.roles[].lastPromoteRequest`)**:
   - An operator sets `spec.roles[i].promoteArtifact` to `{name: "<mkart>", requestID: "<optional-token>"}` (defaulting `requestID` to `name` when omitted).
   - The trigger is edge-based on `(artifactName, requestID)` compared against `status.roles[i].lastPromoteRequest`. Once a request reaches a terminal state (`Succeeded`, `RolledBack`, or `Rejected`), leaving `promoteArtifact` in `spec` does not re-trigger promotion. Setting a new `requestID` triggers a fresh attempt.
   - When the role is `Idle`, the controller processes a pending `promoteArtifact` request before probe cooldown, `RunnerMisconfigured`, and `BudgetExhausted` holds, while still honoring runtime holds (`RolePaused`, `RuntimeControlUnsynced`, `RetirementInProgress`).
   - After preflight validation succeeds, the controller clears `Soft` quarantine (if set), confirms the bundle is pinned on `NodeModelStore`, records `previousKernelArtifact`, commits `ModelDeployment.spec.roles[i].kernelArtifactRef`, allocates a new `activeGeneration`, and transitions directly to `PhasePromoting`.

### User Stories

#### Story 1
As a cluster operator recovering from a false-positive `CanarySLORegression` or transient `RolloutTimeout`, I want to trigger re-promotion of the retained `Soft`-quarantined `ModelKernelArtifact` from `ModelDeploymentForger`, so that the verified kernels re-enter Canary rollout in seconds without spending 30+ minutes re-forging in `ForgeSandbox`.

#### Story 2
As a platform operator promoting a verified artifact built in `Shadow` mode, reverted by `CanarySLOInconclusive`, or retained from an older generation, I want to name that `ModelKernelArtifact` in `spec.roles[].promoteArtifact`, so that I can roll it out under the bound forger's Canary safety gate without suspending the forger or editing `ModelDeployment` directly.

#### Story 3
As a reliability engineer guarding production serving, I want `Hard`-faulted, `DevOnly`, source-lost, or ABI/topology/engine-digest-mismatched artifacts to be strictly rejected from re-promotion, and every accepted re-promotion to run the full Canary readiness, dispatch-hit, and SLO gate with intact rollback to `previousKernelArtifact`, so that re-promotion never weakens serving safety.

### Core Features & Acceptance Criteria

1. **Quarantine Severity Classification and Crash Detection**
   - `ModelKernelArtifactStatus` adds optional `quarantineSeverity` (`"Hard"` | `"Soft"`), regenerated across `v1alpha1`, `v1`, CRDs, and protobufs.
   - `classifyQuarantineSeverity(reason)` returns `Soft` only for `CanarySLORegression` and `RolloutTimeout`, and returns `Hard` for all other reasons (`KernelLoadError`, `UnsupportedKernelArtifact`, `KernelNotDispatched`, `CanaryPodCrash`, `SourceLost`, `DigestMismatch`, `ArtifactMissing`, `Quarantined`, and unknown strings).
   - `effectiveQuarantineSeverity(mka)` returns empty when `status.quarantined == false`, returns `status.quarantineSeverity` when set, and falls back to `classifyQuarantineSeverity(status.quarantineReason)` when `status.quarantineSeverity` is empty.
   - During `reconcilePromotingRole`, if a Canary Pod mounting the candidate `ModelKernelArtifact` suffers a fatal main-container crash (`OOMKilled`, or a non-zero terminated exit code excluding `137` non-OOM and `143` graceful/probe termination), the controller rolls back with reason `CanaryPodCrash` (`Hard`). Node evictions (`PodFailed`) and probe timeouts (`137`/`143`) fall through to `RolloutTimeout` (`Soft`).
   - `rollbackPromotion` writes both `status.quarantined = true` and `status.quarantineSeverity = classifyQuarantineSeverity(reason)` on the failed `ModelKernelArtifact`.

2. **NodeModelStore Pin Retention and Generation Pruning**
   - [`kernelArtifactRequiredNodes`](../pkg/worker/controllers/worker/node_model_store_pins.go) retains the `seedNode` pin for `nodeStore` artifacts when `!mka.Status.Quarantined`, or when `effectiveQuarantineSeverity(mka) == Soft` and a matching non-deleting owning `ModelDeploymentForger` exists (provided the seed node still reports the digest `Ready` or resolution has not completed).
   - `modelKernelArtifactPinChanged` reconciles pin updates on `status.quarantineSeverity` changes, and `modelDeploymentForgerPinChanged` reconciles pin updates on forger creation or deletion so `Soft` seed pins release when the owning forger is deleted.
   - `Hard`-quarantined artifacts drop their `seedNode` pin and remain unpruned as key-suppression tombstones.
   - `Soft`-quarantined artifacts stay protected within the newest `rollout.maxRetainedGenerations` generations (and while referenced by `ModelDeployment`, `ModelDeploymentForger` status, or `spec.roles[].promoteArtifact`), and are pruned when unreferenced beyond `maxRetainedGenerations`.

3. **Artifact Publish Attestation for ABI, Topology, and Engine Digest**
   - When [`reconcilePublishingRole`](../pkg/worker/controllers/worker/model_deployment_forger_phases.go) creates a `ModelKernelArtifact`, it stamps:
     - `forger.gpustack.ai/topology-digest` hashing kernel-relevant topology fields only (`roleName`, `loadBalance`, `declared` parallelism, and `modes` — excluding `replicas` and volatile status-source metadata so autoscaling never invalidates compatible artifacts).
     - `forger.gpustack.ai/engine-image-digest` from `ForgeRequest.EngineImageDigest` or `resolveRoleEngineImageDigest(ctx, md, mdRole.Name, engineImg)` when resolved.
   - [`ModelKernelArtifactWebhook`](../pkg/worker/webhooks/worker/model_kernel_artifact.go) restricts creating, modifying, or removing any `forger.gpustack.ai/*` annotation to the operator worker identity so namespace users cannot spoof execution mode or strip digest attestations.

4. **Typed Role Re-Promotion API and Admission Validation**
   - `ModelDeploymentForgerRoleSpec` adds optional `promoteArtifact`:
     - `name` (`string`, required, DNS-1123 subdomain, max 253 chars, no surrounding whitespace).
     - `requestID` (`string`, optional, max 64 chars, no whitespace; effective ID defaults to `name` when empty).
   - `ModelDeploymentForgerRoleStatus` adds optional `lastPromoteRequest`:
     - `artifactName` (`string`), `requestID` (`string`), `state` (`"Promoting"` | `"Succeeded"` | `"RolledBack"` | `"Rejected"`), `reason` (`string`), `message` (`string`), `observedGeneration` (`int64`), `completedAt` (`*meta.Time`).
   - [`ModelDeploymentForgerWebhook`](../pkg/worker/webhooks/worker/model_deployment_forger.go) validates `promoteArtifact` syntax on create and update.
   - On create, or on update only when `spec.roles[i].promoteArtifact` changes, if the referenced `ModelKernelArtifact` exists in the namespace and `effectiveQuarantineSeverity(mka) == Hard`, admission rejects the request with `Forbidden`. Unchanged `promoteArtifact` entries do not block subsequent `suspend: true` or `mode` edits.

5. **Controller Re-Promotion Preflight, Soft-Quarantine Clearing, and Entry into `PhasePromoting`**
   - In `reconcileIdleRole`, if `roleSpec.PromoteArtifact != nil` and `rs.LastPromoteRequest` does not match `(name, effectiveRequestID)` with a terminal state (`Succeeded`, `RolledBack`, `Rejected`), the controller handles the promote request before probe cooldown, `RunnerMisconfigured`, and `BudgetExhausted` holds.
   - If `effectiveForgerMode(mdf) != Active`, the controller records `lastPromoteRequest.state = Rejected` (`ModeNotActive`).
   - If a runtime hold is active (`RolePaused`, `RuntimeControlUnsynced`, `RetirementInProgress`), the controller records the block condition and requeues without rejecting the request.
   - If `mdRole.KernelArtifactRef` already names `promoteArtifact.name` and the artifact is resolved and unquarantined, the controller records `lastPromoteRequest.state = Succeeded` (`AlreadyActive`) with zero rollout churn.
   - Before modifying `ModelKernelArtifact` or `ModelDeployment`, the controller verifies every precondition and rejects (`state = Rejected` + `RepromotionRejected` Warning Event + `gpustack_forger_repromotions_total{result="rejected"}`) on any failure:
     1. `ModelKernelArtifact` exists in `mdf.Namespace` and is not deleting (`ArtifactNotFound`).
     2. `effectiveQuarantineSeverity(mka) != Hard` (`HardQuarantined`).
     3. Source must be an in-cluster verified `nodeStore` artifact owned by this forger (`spec.source.nodeStore.forgerRef.name == mdf.Name`), rejecting unverified non-`nodeStore` imports (`UnsupportedSource`) or foreign artifacts (`TargetDeploymentMismatch`). `forger.gpustack.ai/verified-execution-mode` must be present and pass `isVerifiedExecutionModeEligibleForActivePromotion` (fail closed on missing or `DevOnly` → `UnverifiedRunnerPromotionBlocked`), and if `forger.gpustack.ai/target-deployment` is set, it must equal `mdf.Spec.TargetRef.Name`.
     4. `ModelKernelArtifactConditionResolved == True` (`ArtifactNotResolved` / `SourceLost`), `status.nodes.ready >= 1` (`SourceLost`), `ModelKernelArtifactConditionPinned == True` (bounded wait up to `failureTimeoutSeconds` → `PinTimeout`, without clearing `Soft` quarantine beforehand), and Peer Sync is enabled on every consumer node lacking a ready copy (`PeerSyncDisabled`, queried via cached informer `r.Client.List`).
     5. Current role hardware and normalized engine version resolve from a healthy leader Pod (bounded wait up to `failureTimeoutSeconds` → `PreflightTimeout`), and `mka.Spec.Compatibility` matches `engine`, normalized `engineVersion` (`major.minor`), `manufacturer`, `architecture`, and every entry in `kernelKeys` passes `modelkernelkey.ParseWithCapabilities` / `MatchesTargetWithCapabilities` (`CompatibilityMismatch`).
     6. If `forger.gpustack.ai/topology-digest` is set on `mka`, it matches the replica-agnostic kernel topology digest (`TopologyMismatch`).
     7. If `forger.gpustack.ai/engine-image-digest` is set on `mka` and the current role resolves a pinned engine image digest, both digests match (`EngineImageDigestMismatch`).
   - After preflight passes:
     1. If `mka.Status.Quarantined` is `true` (`Soft`), the controller clears `Quarantined`, `QuarantineSeverity`, `QuarantineReason`, and `QuarantineMessage` on `mka.Status` (restoring the prior `Soft` quarantine if subsequent status persistence or commit fails).
     2. The controller persists `rs.ActiveGeneration = nextGenerationNumber(...)`, `rs.PreviousKernelArtifact`, `rs.ActiveKernelArtifact = mka.Name`, `rs.Phase = PhasePromoting`, and `rs.LastPromoteRequest = {..., State: Promoting}` via `updateStatus` **before** calling `commitRoleKernelArtifact`, guaranteeing the Canary SLO gate always sees `PhasePromoting` and controller restarts never lose generation state.
     3. The controller then commits `mdRole.KernelArtifactRef = mka.Name` via `commitRoleKernelArtifact`, emits `QuarantineCleared` and `RepromotionStarted`, and increments `gpustack_forger_repromotions_total{result="started"}`. On `Invalid`/`Forbidden` commit refusal, it restores prior `Soft` quarantine and rolls status back to `Rejected` (`PromotionRejected`).

6. **Full Canary Gate Preservation, Rollback Safety, and Zero Double-Billing**
   - [`evaluateReplacementSlotCanarySLOGate`](../pkg/worker/controllers/worker/model_deployment_kernel.go) never skips the Canary SLO gate when `rs.Phase == PhasePromoting && rs.ActiveKernelArtifact == mkaName`.
   - [`hasTerminalGenerationOutcome`](../pkg/worker/controllers/worker/model_deployment_forger_binding.go) checks terminal outcome against the active promotion generation when `rs.Phase == PhasePromoting`, so `rollbackUncommittedPromotions` and `recoverDecision` handle in-flight re-promotions of older artifact names accurately across controller restarts, suspend, or mode changes.
   - When a re-promotion converges in `reconcilePromotingRole`:
     - Generation outcome is recorded with `Outcome = Promoted`, `Reason = "Repromoted"`, and `Usage = nil` (never reading `forger.gpustack.ai/generation-usage` from the reused `mka`, preventing double-billing in `mdf.Status.Usage` and Prometheus LLM counters).
     - `rs.LastPromoteRequest` transitions to `State = Succeeded`, `Reason = "Promoted"`, `CompletedAt = now`.
     - `gpustack_forger_repromotions_total{result="succeeded"}` increments.
   - When a re-promotion rolls back in `rollbackPromotion` or reverts in `revertInconclusivePromotion`:
     - Target `ModelDeployment` reverts to `rs.PreviousKernelArtifact`.
     - `rollbackPromotion` re-quarantines `mka` with `classifyQuarantineSeverity(reason)` (`Hard` or `Soft`); `revertInconclusivePromotion` leaves `mka` unquarantined.
     - Generation outcome records `Usage = nil` (no double-billing).
     - `rs.LastPromoteRequest` transitions to `State = RolledBack`, `Reason = <reason>`, `Message = <message>`, `CompletedAt = now`.
     - `gpustack_forger_repromotions_total{result="rolled_back"}` increments.

7. **Observability and Documentation**
   - Register `gpustack_forger_repromotions_total{result}` (`started`, `succeeded`, `already_active`, `rolled_back`, `rejected`) in [`pkg/worker/controllers/worker/model_deployment_forger_metrics.go`](../pkg/worker/controllers/worker/model_deployment_forger_metrics.go), recorded after status persistence succeeds.
   - Keep `gpustack_forger_rollbacks_total{reason}` unchanged for dashboard compatibility.
   - Update [`docs/modules/model-deployment/forger.md`](../docs/modules/model-deployment/forger.md), [`docs/reference/model-deployment-forger-internals.md`](../docs/reference/model-deployment-forger-internals.md), and [`docs/README.md`](../docs/README.md).

### Notes / Constraints / Caveats

- **CRD & Proxy Alignment**: Public `worker.gpustack.ai/v1` types in [`api/worker/v1/model_deployment_forger.go`](../api/worker/v1/model_deployment_forger.go) and [`api/worker/v1/model_kernel_artifact.go`](../api/worker/v1/model_kernel_artifact.go) alias `v1alpha1`. All new fields are optional and additive; run `make generate` after editing `api/worker/v1alpha1/`.
- **Legacy Artifacts Without Digest Annotations**: Artifacts published before this change lack `forger.gpustack.ai/topology-digest` and `forger.gpustack.ai/engine-image-digest`. Re-promotion still enforces `spec.compatibility` (`engine`, normalized `engineVersion`, `manufacturer`, `architecture`, `kernelKeys`), `verified-execution-mode`, `target-deployment`, `Resolved=True`, and `Nodes.Ready >= 1`, and enforces digest equality whenever those annotations exist.
- **No Unbounded Re-Promotion Loops**: Once `lastPromoteRequest` records a terminal state for `(artifactName, requestID)`, the controller never re-runs that request until the operator changes `name` or `requestID`.
- **Single-Role Independence**: In multi-role forgers (`prefill` + `decode`), setting `promoteArtifact` on one role affects only that role.

### Boundaries

- **Always:**
  - Keep `status.quarantined = true` on rollback for both `Hard` and `Soft` severities.
  - Run every accepted re-promotion through `PhasePromoting` and the full Canary readiness, dispatch-hit, and SLO gate.
  - Preserve `previousKernelArtifact` before mutating `ModelDeployment.spec.roles[].kernelArtifactRef`.
  - Keep `ModelKernelArtifact.status` writable only by the operator worker identity.
  - Run `make generate`, `make lint`, `make lint docs`, and targeted `go test` suites, and sign commits with DCO (`git commit -s`).
- **Ask first:**
  - Before changing `CanarySLOInconclusive` or `Shadow` mode to trigger automatic re-promotion without explicit `promoteArtifact`.
  - Before relaxing `Hard` quarantine refusal or allowing any override flag to bypass `Hard` quarantine.
- **Never:**
  - Never allow a `Hard`-quarantined, `DevOnly`, or ABI/topology/engine-digest-mismatched artifact to enter `PhasePromoting`.
  - Never bypass `evaluateReplacementSlotCanarySLOGate` on a re-promoted artifact.
  - Never double-bill ForgeSandbox LLM token or cost usage on a re-promotion generation.
  - Never edit the `main` branch directly; keep all work in this worktree.

### Risks and Mitigations

- **Risk**: `hasTerminalGenerationOutcome` sees an older `RolledBack` record for the same `ArtifactName` and skips the Canary SLO gate on re-promotion. → **Mitigation**: Gate the skip check on `rs.Phase != PhasePromoting` and compare active generation numbers rather than bare artifact names; add dedicated unit tests proving slot-1 Canary SLO gate and dispatch-hit checks execute during re-promotion.
- **Risk**: A kernel segfault crashes the Canary Pod before sentinel exposes `kernel_load_error`, causing `RolloutTimeout` to misclassify a crash as `Soft`. → **Mitigation**: Inspect main-container termination and restart counts on live/terminated Canary Pods mounting the candidate bundle and classify crashes as `CanaryPodCrash` (`Hard`).
- **Risk**: Soft-quarantined artifacts accumulate pins indefinitely on `NodeModelStore` and exhaust the 256-pin cap. → **Mitigation**: Retain `Soft` pins only while the artifact exists within `rollout.maxRetainedGenerations`, and allow `pruneRetiredKernelArtifacts` to prune unreferenced `Soft` artifacts beyond `maxRetainedGenerations`.
- **Risk**: Re-promoting an existing artifact re-reads its `forger.gpustack.ai/generation-usage` annotation and inflates `status.usage` and Prometheus LLM cost counters. → **Mitigation**: Detect active re-promotion (`lastPromoteRequest.state == Promoting`) and pass `Usage: nil` when committing generation outcomes.
- **Risk**: Controller restarts mid-re-promotion (after `commitRoleKernelArtifact` but before status persistence) and loses track of `lastPromoteRequest` or `previousKernelArtifact`. → **Mitigation**: Persist `lastPromoteRequest.state = Promoting` and `rs.Phase = PhasePromoting` cleanly, and align `recoverDecision` with `spec.roles[].promoteArtifact` and `hasTerminalGenerationOutcome` so restart recovery resumes `PhasePromoting` and preserves rollback safety.

## Design Details

### Commands

```bash
# Regenerate APIs, CRDs, deepcopy, and protobufs after editing api/worker/v1alpha1/
make generate

# Run unit tests across API, webhooks, and worker controllers
go test -race ./api/worker/... ./pkg/worker/webhooks/worker/... ./pkg/worker/controllers/worker/...

# Run repository linters (Go, shell, and docs)
make lint
make lint docs
```

### Project Structure

- `api/worker/v1alpha1/model_kernel_artifact.go` — `ModelKernelArtifactQuarantineSeverity` (`Hard` / `Soft`) and `status.quarantineSeverity`.
- `api/worker/v1alpha1/model_deployment_forger.go` — `ModelDeploymentForgerPromoteArtifactSpec`, `ModelDeploymentForgerPromoteRequestStatus`, `ModelDeploymentForgerPromoteRequestState`, and reason constants.
- `api/worker/v1/` — generated v1 views mirroring `v1alpha1` types.
- `pkg/worker/webhooks/worker/model_deployment_forger.go` — admission validation for `spec.roles[].promoteArtifact` and fast-fail `Hard`-quarantine rejection on changed requests.
- `pkg/worker/controllers/worker/model_deployment_forger_phases.go` — quarantine severity classification, `CanaryPodCrash` detection, MKA topology/engine-digest annotations, `reconcileRolePromoteRequest`, `PhasePromoting` re-promotion handling, and `Soft`-aware retention pruning.
- `pkg/worker/controllers/worker/model_deployment_forger_binding.go` — `hasTerminalGenerationOutcome`, `rollbackUncommittedPromotions`, and `recoverDecision` alignment for re-promotion.
- `pkg/worker/controllers/worker/model_deployment_kernel.go` — Canary SLO gate enforcement during active `PhasePromoting` re-promotion.
- `pkg/worker/controllers/worker/node_model_store_pins.go` — `seedNode` pin retention for `Soft`-quarantined `nodeStore` artifacts and pin predicate updates.
- `pkg/worker/controllers/worker/model_deployment_forger_metrics.go` — `gpustack_forger_repromotions_total{result}` Prometheus counter.
- `docs/modules/model-deployment/forger.md` & `docs/reference/model-deployment-forger-internals.md` — user guide and internal contract updates.

### Code Style

Follow repository Go and Kubernetes conventions (`snake_case` Go filenames, explicit error handling, plain short comments with no task IDs or emoji, table-driven tests with fake clients). Example additive API types:

```go
// ModelKernelArtifactQuarantineSeverity classifies whether quarantine is a Hard runtime fault or a
// Soft environmental or SLO rollback eligible for explicit re-promotion.
// +enum
type ModelKernelArtifactQuarantineSeverity string

const (
	ModelKernelArtifactQuarantineSeverityHard ModelKernelArtifactQuarantineSeverity = "Hard"
	ModelKernelArtifactQuarantineSeveritySoft ModelKernelArtifactQuarantineSeverity = "Soft"
)

// ModelDeploymentForgerPromoteArtifactSpec requests explicit promotion of an existing verified
// ModelKernelArtifact onto one role without launching ForgeSandbox.
type ModelDeploymentForgerPromoteArtifactSpec struct {
	Name      string `json:"name" protobuf:"bytes,1,name=name"`
	RequestID string `json:"requestID,omitempty" protobuf:"bytes,2,opt,name=requestID"`
}
```

### Implementation Plan

- [x] **T1 · API types and code generation**: Add `ModelKernelArtifactQuarantineSeverity` (`Hard` / `Soft`) and `status.quarantineSeverity` in `api/worker/v1alpha1/model_kernel_artifact.go`; add `spec.roles[].promoteArtifact`, `status.roles[].lastPromoteRequest`, and reason constants in `api/worker/v1alpha1/model_deployment_forger.go`; update API schema tests and regenerate CRDs, deepcopy, apiservice, and protobufs with `make generate`.
- [x] **T2 · Quarantine severity classification, crash detection, and pin retention**: Add `classifyQuarantineSeverity` and `effectiveQuarantineSeverity` (with legacy `QuarantineReason` fallback), detect `CanaryPodCrash` (`Hard`) on crashed Canary Pods mounting the candidate artifact, record `QuarantineSeverity` in `rollbackPromotion`, keep `seedNode` pins for `Soft`-quarantined `nodeStore` artifacts in `node_model_store_pins.go`, and prune unreferenced `Soft`-quarantined artifacts beyond `maxRetainedGenerations` while keeping `Hard` tombstones.
- [x] **T3 · Artifact publish attestation**: Stamp `forger.gpustack.ai/topology-digest` and `forger.gpustack.ai/engine-image-digest` annotations when `reconcilePublishingRole` creates a `ModelKernelArtifact`.
- [x] **T4 · Webhook validation and controller re-promotion flow**: Validate `spec.roles[].promoteArtifact` syntax and reject newly-requested `Hard`-quarantined artifacts in `ModelDeploymentForgerWebhook`; implement `reconcileRolePromoteRequest` in `reconcileIdleRole` covering preflight compatibility/ABI/topology/engine-digest/execution-mode/residency checks, `Soft` quarantine clearing, pin wait, `previousKernelArtifact` preservation, and transition to `PhasePromoting`.
- [x] **T5 · Canary SLO gate, restart recovery, zero double-billing, and metrics**: Prevent `evaluateReplacementSlotCanarySLOGate` from skipping active `PhasePromoting` re-promotions, align `hasTerminalGenerationOutcome` / `rollbackUncommittedPromotions` / `recoverDecision`, suppress ForgeSandbox LLM usage billing on re-promotion generations, update `lastPromoteRequest` terminal states in promote/rollback/inconclusive paths, and register `gpustack_forger_repromotions_total{result}`.
- [x] **T6 · Tests, documentation, and verification**: Add table-driven unit tests for API, webhooks, pinning, quarantine severity, and re-promotion positive/negative flows; update `docs/modules/model-deployment/forger.md`, `docs/reference/model-deployment-forger-internals.md`, and `docs/README.md`; run `make generate`, `go test -race`, `make lint`, and `make lint docs`.

### Test Plan

1. **API & CRD schema (`api/worker/v1alpha1`)**: Verify OpenAPI schema exposes `status.quarantineSeverity` (`Hard`/`Soft`), `spec.roles[].promoteArtifact` (`name`, `requestID`), and `status.roles[].lastPromoteRequest` (`Promoting`/`Succeeded`/`RolledBack`/`Rejected`).
2. **Webhook validation (`pkg/worker/webhooks/worker`)**: Table-driven tests covering valid `promoteArtifact`, invalid name/requestID syntax, `Hard`-quarantined rejection on create/update, `Soft`-quarantined and unquarantined acceptance, and unchanged `promoteArtifact` allowed when toggling `suspend` or `mode`.
3. **Pin retention & pruning (`pkg/worker/controllers/worker`)**: Verify `Soft`-quarantined `nodeStore` MKA retains its `seedNode` pin within `maxRetainedGenerations` and is pruned beyond `maxRetainedGenerations`; verify `Hard`-quarantined MKA drops its `seedNode` pin and stays unpruned as a tombstone; verify legacy MKA without `quarantineSeverity` infers `Soft` for `CanarySLORegression`/`RolloutTimeout` and `Hard` otherwise.
4. **Re-promotion positive paths (`pkg/worker/controllers/worker`)**:
   - Re-promote `Soft`-quarantined MKA (`CanarySLORegression`) → skips `ForgeSandbox`, bypasses probe cooldown, clears quarantine (`QuarantineCleared`), preserves `previousKernelArtifact`, commits `kernelArtifactRef`, enters `PhasePromoting`, runs full Canary SLO + dispatch-hit gate (not bypassed by prior `RolledBack` history!), converges to `Succeeded` without double-billing `status.usage`.
   - Re-promote unquarantined MKA (Shadow-published / `CanarySLOInconclusive` / older generation) and already-active no-op (`AlreadyActive`).
   - Re-promote legacy `Soft`-quarantined MKA (empty `quarantineSeverity`, unpinned) → clears quarantine, waits for pin, then promotes.
   - Retry same artifact after rollback by bumping `requestID`; verify unchanged `(name, requestID)` does not loop.
5. **Re-promotion negative & fault paths (`pkg/worker/controllers/worker`)**:
   - Reject `Hard`-quarantined (`KernelLoadError`, `UnsupportedKernelArtifact`, `KernelNotDispatched`, `CanaryPodCrash`), `DevOnly`, missing, `SourceLost` / 0 ready nodes, `PeerSyncDisabled`, `ModeNotActive`, `TargetDeploymentMismatch`, `CompatibilityMismatch` (engine/version/arch/kernelKey), `TopologyMismatch`, and `EngineImageDigestMismatch`.
   - Canary Pod crash during rollout classifies rollback as `CanaryPodCrash` (`Hard`), preventing subsequent re-promotion.
   - Re-promoted artifact failing Canary SLO or load check rolls back cleanly to `previousKernelArtifact`, re-quarantines with proper severity, sets `lastPromoteRequest.state = RolledBack`, and does not double-bill usage.

## Alternatives

- **Annotation-triggered re-promotion (`forger.gpustack.ai/repromote` JSON map)**: Avoids adding spec fields on `ModelDeploymentForger`, but loses OpenAPI schema validation and `kubectl explain`, requires mutating or encoding nonces inside user annotations for retry idempotency, and forces `modelDeploymentForgerPredicate` to watch annotations. Rejected in favor of typed role-scoped spec and status fields.
- **Dedicated `ModelKernelPromotion` action CRD**: Provides a separate one-shot object per attempt, but adds a new CRD, RBAC, v1 extension API proxy, webhooks, and cleanup lifecycle outside `ModelDeploymentForger`'s single-CR control surface. Rejected as overly heavyweight.
- **Automatic re-promotion on `CanarySLORegression` or `CanarySLOInconclusive`**: Risks repeated serving Pod restarts during real SLO regressions or low-traffic maintenance windows. Rejected in favor of explicit operator intent.

## Open Questions

None.
