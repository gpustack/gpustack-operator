# KEP: Required Intra-Node Accelerator Placement (`required-id` / `required-index`)

Status: Shipped
Type: Feature

- **Date:** 2026-12-30
- **PR:** `gpustack/gpustack-operator#1076` (supersedes `#1041`)

## Summary

Add two Pod-level annotations to `device-manager`'s device plugin and `PodWebhook` —
`device.gpustack.ai/accelerator.required-id` and `device.gpustack.ai/accelerator.required-index` —
as the strict, non-fallback counterparts to the existing advisory
`device.gpustack.ai/accelerator.preferred-id` and `device.gpustack.ai/accelerator.preferred-index`
annotations. When present on a `Pod`, `GetPreferredAllocation` filters candidate cards down to the
required set before applying any preference ordering, and `Allocate` rejects any card outside that
set with gRPC `FailedPrecondition` (causing kubelet to fail admission rather than silently falling
back to another accelerator on the node).

## Motivation

Today the operator offers only advisory intra-node card selection via
`device.gpustack.ai/accelerator.preferred-id` and `device.gpustack.ai/accelerator.preferred-index`.
Because kubelet treats `GetPreferredAllocation` as a soft hint and the plugin itself falls back to
unselected cards whenever the preferred card is temporarily unavailable, a `Pod` whose external
scheduler (such as GPUStack Server's GPU scheduler, resource-pool rotation, or `gpustack-runtime`)
has already pinned a specific accelerator can silently receive a different accelerator on the same
node.

That silent fallback causes ledger divergence whenever an external control plane accounts for VRAM,
exclusive ownership, or co-located sleeping engines per physical card: the control plane assumes the
container landed on card A while kubelet mounted card B.

### Goals

1. Provide strict, fail-closed intra-node accelerator pinning via Pod annotations:
   - `device.gpustack.ai/accelerator.required-id`: comma-separated
     `Devices.spec.groups[].accelerators[].id` values.
   - `device.gpustack.ai/accelerator.required-index`: comma-separated non-negative integer
     `Devices.spec.groups[].accelerators[].index` values scoped to the resource server's
     manufacturer.
2. Enforce the constraint at every node-local allocation path (`GetPreferredAllocation` and
   `Allocate` across `Exclusive`, `Shared`, `Sliced`, and `Partitioned` modes), including unqueued
   Pods in `gpustack-system` that bypass Kueue.
3. Preserve full backward compatibility with `preferred-id` / `preferred-index` so existing Pods
   continue working without restarts during operator or runtime upgrades.
4. Validate `required-id` / `required-index` syntax at `PodWebhook` admission for queued Pods and
   fail closed in `deviceplugin` for Pods that bypass `PodWebhook`.
5. Keep `Devices` strictly read-only from external callers — no desired-state writes to `Devices`,
   no `DevicesGroup` API changes, and no Kueue / `ClusterQueue` / `InstanceType` coupling.

### Non-Goals

1. **No operator-managed resource pools or per-card reservation ledger:** The operator does not
   define or track per-card pool ownership on `Devices` annotations, does not mirror pool state onto
   `Node` annotations, and does not block ordinary/external Kueue Pods from using idle cards on a
   node. Multi-tenant isolation from external Kubernetes workloads belongs at the `Node` boundary
   (node labels / `ResourceFlavor` / taints), not inside `Devices`.
2. **No Kueue `WorkloadWebhook` or `gpustack-node-devices` AdmissionCheck waiting semantics:** Pods
   pinned directly by GPUStack Server run in `gpustack-system`, which Kueue's default
   `managedJobsNamespaceSelector` excludes. Wait-and-retry for temporarily busy required cards is
   owned by the caller's controller (or standard Pod recreation).
3. **No changes to `Devices` CRD schema (`api/worker/v1alpha1`) or External device plugin modes:**
   External vendor device plugins do not read GPUStack annotations; `required-*` applies only when
   GPUStack's `Managed` device plugin serves the resource.
4. **No changes to `preferred-id` / `preferred-index` semantics:** Existing advisory hints keep their
   exact fallback behavior when `required-*` is absent.

## Proposal

### User Stories

#### Story 1 — GPUStack-Scheduled Deployment Strict Pinning (`gpustack-runtime`)

As a GPUStack platform operator running GPUStack Server's scheduler on Kubernetes, when GPUStack
assigns a model instance to GPU index `0` on node `worker-1`, I want the Pod to mount GPU `0` or
fail admission cleanly rather than silently landing on GPU `1` if GPU `0` is momentarily draining.

#### Story 2 — Single-GPU Resource Pool Rotation and Sleep (`gpustack`)

As a GPUStack Enterprise user running a single-GPU resource pool (STOP or Sleep swap mode) on
Kubernetes, when GPUStack Server rotates Model A off card `GPU-aaa` and places Model B onto
`GPU-aaa` (using `.shared` for Sleep), I want the operator's device plugin to hand Model B only
`GPU-aaa` — never a sibling card on the same node — while GPUStack Server remains the single control
plane for pool membership and scheduling.

#### Story 3 — Rolling Upgrade Without Pod Restarts

As a cluster administrator upgrading `gpustack-operator` and `gpustack-runtime`, I want existing
running Pods annotated with `preferred-index` (or carrying no required annotation) to keep running
without forced eviction or recreation, and I want callers to be able to carry both `required-*` and
`preferred-*` during staged rollouts.

### Core Features & Acceptance Criteria

#### F1 — Symmetric Required Accelerator Annotations & Parsing (`pkg/deviceplugin/required_accelerator.go`)

- Annotation keys:
  - `device.gpustack.ai/accelerator.required-id`
  - `device.gpustack.ai/accelerator.required-index`
- Precedence:
  - Presence of `required-id` in `Pod.metadata.annotations` — even with an empty or malformed value —
    overrides `required-index` (identical to `preferred-id` over `preferred-index`).
  - `required-index` is evaluated only when `required-id` is absent.
- Fail-closed validation:
  - Empty value, whitespace-only value, or empty comma-separated segments (e.g. `""`, `" , "`,
    `"GPU-0,,GPU-1"`) produce an invalid claim that refuses every accelerator.
  - After trimming whitespace, each `required-index` token must be a canonical non-negative
    ASCII decimal integer fitting a signed 64-bit integer. Signs, leading zeros except for `0`,
    and non-ASCII digits invalidate the entire claim.
  - `required-index` resolves against `Devices.spec.groups[].accelerators[]` filtered to the
    resource server's `Manufacturer`. If `Devices` is unavailable (`nil`), the claim fails closed.
    If no accelerator on the node matches the requested index(es), the allowed set is non-nil empty
    and refuses every accelerator.
- Acceptance criteria:
  - Unit tests cover absent annotations, valid `required-id`, valid `required-index`, manufacturer
    scoping, precedence when both are present (including empty `required-id`), unknown IDs/indexes,
    malformed values, and `nil` `Devices`.

#### F2 — Enforcement in `GetPreferredAllocation` and `Allocate` (`pkg/deviceplugin/server.go`, `controller.go`)

- `GetPreferredAllocation` (`Exclusive`, `Shared`, `Sliced`):
  - Removes every accelerator rejected by the Pod's required claim from `availableResTokensMap`
    before `selectPreferredUnits` runs, so neither preference ranking nor unselected fallback can
    offer a disallowed card.
  - Only the current container's prior claim is exempt on replay. A pending release restores
    the earlier claim, if any, and voids the failed allocation.
  - Check reserved candidates only when replay is the sole option, as in `Allocate`. Return an empty hint without a gRPC error on
    lookup failure or ambiguity.
  - Existing `preferred-id` / `preferred-index` annotations continue to rank cards *within* the
    allowed required set.
- `Allocate` (`Exclusive`, `Shared`, `Sliced`, `Partitioned`):
  - `decideAllocation` runs `rejectUnrequiredCards` for `Exclusive`, `Shared`, and `Sliced`
    allocations and returns `codes.FailedPrecondition` naming the Pod, required set, rejected card,
    and reason whenever kubelet offers a card outside the required set (and not already held by the
    current container).
  - `partitionCandidates` excludes any accelerator rejected by the Pod's required claim in
    `Partitioned` mode, both in `candidateFeasible` and `choosePartitionCards`. A constrained request
    with no fitting placement returns `FailedPrecondition`. Unconstrained exhaustion retains
    `ResourceExhausted`.
  - `getAllocatingPod` runs `rejectMixedClaims` via `_AllocationMatch.ClaimVerdict` when multiple
    eligible pending Pods on the same node have differing required-claim verdicts and kubelet's
    pending record cannot disambiguate which Pod the RPC serves. Compare the resolved constraint
    and sorted replay exemptions, even when both candidates accept or both refuse the offer.
    Mixed claims return `FailedPrecondition` before writing a reservation.
- Acceptance criteria:
  - Unit tests verify `GetPreferredAllocation` filtering + composition with `preferred-*`,
    `Allocate` acceptance on required cards, `Allocate` refusal (`FailedPrecondition`) on
    non-required cards and invalid annotations across `Exclusive`/`Shared`/`Sliced`/`Partitioned`,
    already-held card exemption, and `rejectMixedClaims` disambiguation.

#### F3 — `PodWebhook` Admission Validation (`pkg/worker/webhooks/worker/pod.go`)

- `ValidateCreate` rejects prefilled `device.gpustack.ai/accelerator.allocated` on Pods covered by
  the webhook. Updates remain available for device-plugin bookkeeping.
- `validatePodAcceleratorRequest` validates `required-id` and `required-index` annotations whenever
  present on Pods handled by `PodWebhook` (queued Pods).
- Invalid values are rejected immediately at `CREATE` time with `field.Invalid` anchored at
  `metadata.annotations.<key>`.
- Acceptance criteria:
  - Unit tests verify acceptance of valid `required-id` / `required-index` and rejection of empty,
    blank-segment, negative, or non-numeric values.

#### F4 — Documentation (`docs/modules/devices/requests.md`, `docs/reference/devices-discovery.md`)

- Document `required-id` and `required-index` alongside `preferred-id` and `preferred-index` with
  clear examples, precedence rules, failure behavior (`UnexpectedAdmissionError`), and scope
  boundaries (`Managed` mode only, Pod-wide scope).

### Notes / Constraints / Caveats

- **Device-plugin refusal semantics:** Unlike Kueue admission checks, a rejection in `Allocate`
  causes kubelet to transition the Pod to `Failed` with reason `UnexpectedAdmissionError`. Callers
  that expect a busy card to become free (such as GPUStack's `ServeManager` during resource-pool
  swaps) already handle `UnexpectedAdmissionError` by recreating the Pod on retry.
- **No node-level scheduling effect:** Both `required-id` and `required-index` are intra-node
  directives evaluated after the Pod lands on a node. Callers must still pin the target node via
  `spec.nodeName` or `spec.nodeSelector`.
- **Managed allocator only:** Nodes running external vendor device plugins (`External` mode) do not
  route `Allocate` through GPUStack's `deviceplugin`, so `required-*` annotations have no effect
  there.

### Boundaries

- **Touches only:** `pkg/deviceplugin/`, `pkg/worker/webhooks/worker/pod.go`, `docs/`, and `specs/`.
- **Does not touch:** `api/worker/`, `pkg/devicemanager/detector/`, `pkg/nodefeature/`,
  `pkg/worker/controllers/worker/`, `pkg/worker/webhooks/worker/workload.go`, or Helm chart
  manifests.

### Risks and Mitigations

| Risk | Mitigation |
| --- | --- |
| Existing Pods with `preferred-index` affected on operator upgrade | `preferred-id` and `preferred-index` remain untouched; `Allocate` only restricts Pods that explicitly set `required-id` or `required-index`. |
| Multi-container Pod or kubelet `Allocate` replay rejected | `heldCards` uses only the current container's prior claim, with reservation and pending-release precedence. |
| Concurrent pending Pods with different `required-*` claims misidentified when kubelet pending lookup is unavailable | `rejectMixedClaims` refuses ambiguous `Allocate` calls whose unclaimed candidates disagree on their required-claim verdict. |
| Typo or empty annotation silently falls back to any GPU | Fail-closed parsing in `deviceplugin` rejects every card on empty/malformed values; `PodWebhook` additionally rejects malformed values at `CREATE` time for queued Pods. |
| External Kueue Pods on the same node take an idle card that an external control plane considers reserved | Explicitly out of scope for `required-*`; operators isolating nodes from external Kubernetes workloads use standard Node labels / `ResourceFlavor` / taints. |

## Design Details

### Implementation Plan

1. Add `pkg/deviceplugin/required_accelerator.go` with `RequiredAcceleratorIDAnnoKey`,
   `RequiredAcceleratorIndexAnnoKey`, `RequiredAccelerators`, `ValidateRequiredAcceleratorAnnotations`,
   and `RequiredAcceleratorsOf`.
2. Wire `RequiredAcceleratorsOf` into `pkg/deviceplugin/server.go`:
   - Filter `availableResTokensMap` in `getContainerPreferredAllocationResponse` (preserving
     `heldCards`).
   - Pass `ClaimVerdict` to `getAllocatingPod` and enforce `rejectUnrequiredCards` in
     `decideAllocation`.
   - Filter `partitionCandidates` in `candidateFeasible` and `choosePartitionCards`.
3. Add `ClaimVerdict` and `rejectMixedClaims` to `pkg/deviceplugin/controller.go`.
4. Wire `deviceplugin.ValidateRequiredAcceleratorAnnotations` into `validatePodAcceleratorRequest`
   in `pkg/worker/webhooks/worker/pod.go`.
5. Add unit tests across `pkg/deviceplugin` and `pkg/worker/webhooks/worker`, and update
   `docs/modules/devices/requests.md` and `docs/reference/devices-discovery.md`.

### Test Plan

#### Unit tests

- `pkg/deviceplugin/required_accelerator_test.go`: parsing, validation, precedence (`required-id`
  over `required-index`), manufacturer scoping of `required-index`, fail-closed handling on empty,
  malformed, unknown, and `nil` `Devices` inputs.
- `pkg/deviceplugin/required_accelerator_test.go`: `GetPreferredAllocation` filtering & composition with
  `preferred-*`; `Allocate` acceptance and `FailedPrecondition` refusal across `Exclusive`,
  `Shared`, `Sliced`, and `Partitioned`; already-held card exemption.
- `pkg/deviceplugin/required_accelerator_test.go`: `rejectMixedClaims` when multiple pending Pods have
  conflicting required claims vs identical claims vs single kubelet-narrowed Pod.
- `pkg/worker/webhooks/worker/pod_test.go`: `PodWebhook.ValidateCreate` acceptance and rejection of
  `required-id` and `required-index` annotations.

#### Integration / Upgrade Verification

- Run `go test ./pkg/deviceplugin/... ./pkg/worker/webhooks/worker/...` cleanly.
- Verify on `gpustack-runtime` that upgrading from `preferred-index` to `required-index` does not
  restart already-running Pods.

## Alternatives

### Alternative A — Per-Card Pool Annotations on `Devices` + Kueue Integration (Previous PR Draft)

Annotating `Devices` with `device.gpustack.ai/accelerator.pools` and wiring pool checks through
Kueue `WorkloadWebhook`, `node_fit_label`, and `gpustack-node-devices` AdmissionCheck was prototyped
and rejected because:
- `Devices` is an observed runtime ledger owned by `device-manager`, not a desired-state config API.
- Splitting cards inside a node conflicts with `ClusterQueue` / `ResourceFlavor` / `InstanceType`
  capacity views and required `Node` mirrors (`pools-last-known`), delete-recreate plumbing, and a
  breaking `DevicesGroup.Memory` `uint64 -> int64` Go API change.
- Kueue's default `managedJobsNamespaceSelector` excludes `gpustack-system`, so GPUStack-managed
  model Pods bypassed the Kueue admission check anyway.

### Alternative B — Node-Level Isolation Only (No `required-*` Annotations)

Isolating entire nodes via Node labels / `ResourceFlavor` / taints cleanly separates external
Kubernetes workloads from GPUStack-managed nodes, and remains the recommended boundary for external
workloads. However, on a multi-GPU node managed by GPUStack Server, `preferred-id` /
`preferred-index` alone still allows kubelet/deviceplugin to fall back to a sibling GPU during
single-card placement or `.shared` Sleep co-location. `required-id` / `required-index` fills that
narrow execution-layer gap without introducing any pool state into the operator.

### Alternative C — New Desired-State GPU/Pool CRD in Operator

Introducing a dedicated desired-state CRD for per-card pools in the operator would require splitting
`ClusterQueue` / `ResourceFlavor` / `InstanceType` accounting and synchronizing dual control planes
between GPUStack Server and `gpustack-operator`. That investment is unnecessary when GPUStack
Server already owns resource-pool scheduling and only needs strict card binding at the device-plugin
layer.

## Open Questions

- None blocking this PR. Follow-up `gpustack-runtime` adoption of `required-index` (with
  non-restarting Pod equality for existing `preferred-index` Pods) will be tracked in
  `gpustack/runtime`.
