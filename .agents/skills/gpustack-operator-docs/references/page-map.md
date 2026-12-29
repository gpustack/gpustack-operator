# Page map — what each page owns, and what it must not absorb

One page owns each fact. When two pages could plausibly carry it, the owner is the one whose **reader**
needs it to finish their task; everyone else links.

## Reader boundary

The page ownership below covers the reader's configuration and operational questions. Source-file
proofs, internal call chains, historical measurements and design alternatives are owned by the
corresponding `specs/` document, even where an older entry below names those details. Preserve missing
technical material in that spec before removing it from a guide. Contributor pages may retain source
navigation because editing the implementation is their reader's task.

## `README.md` (project front page)

**Owns** — the features, installation and uninstallation, capability Usage examples, accelerator support
and license.

**Never** — reconciler names, label schemas, rationale, anything that changes more often than a
release. A user who needs those follows a link.

**Pinned** — the matrix's slicing columns come from `pkg/nodefeature/knowns.go` and each detector's
`LogicalSliced.Count`. Re-check both when a vendor gains or loses a mode.

## `docs/README.md` (index)

**Owns** — reading paths, the three zone tables (`All pages`, `Reference`, `Contribute`), and module
routing to guides, specs, code entry points, related modules and skills. It is the shared local
navigation source; the site generates `llms.txt` from its zone tables.

**Never** — content. If you are explaining something here, it belongs on a page.

**Rule** — a new page needs a row in its zone table (`All pages`, `Reference`, or `Contribute`). A new capability needs a module entry, and changes to
code entry points, owning specs or skill inputs must update the entry in the same PR.
`make lint docs` checks coverage, paths and generated exports; review checks the relationships.

## `docs/reference/README.md` (reference hub)

**Owns** — flat LLM navigation across `docs/reference/*.md`: task routing (naming each reference page
and the public guide that owns the operator task), exact API/field/condition aliases, and evidence
labels (`contract`, `recorded capture`, or `synthetic simulation`).

**Never** — operator tutorials, `## Contents`, self-links, or a `**Next**` footer. Every topic page
under `docs/reference/*.md` must be linked from here.

## `docs/getting-started/architecture.md` (overview, ≤ ~200 lines)

**Owns** — the four components, the capability diagram, device scheduling, optional model delivery
and KV cache, request admission, vocabulary and the map of deep pages. The diagram shows how GPU
Instances, model deployments, devices, RDMA and topology share the workload flow.

**Never** — a new mechanism, a label table, a webhook rule, a measured failure story. It gains at most
one clause and a link when a deep page grows.

**Test** — a reader who knows Kubernetes but not this project should answer "what does it do, and what
happens to my request" from this page alone, in under 10 minutes.

## `docs/reference/devices-discovery.md` (stages 1–2)

**Owns** — NFD's three jobs, the general (CPU) node key, the `gpustack-cpu-info` rule and the
manufacturer map, the Device Manager DaemonSets, the accelerator label table, the `Devices` ledger, the
device-plugin allocator (per-family injection, vendor quirks), SSH-sidecar visibility, cross-mode
exclusion, `GetPreferredAllocation` placement, the partitioned family's fungible tokens, the
one-driver-stack-per-node guard.

**Never** — how those labels become Kueue objects (that is `docs/reference/devices-scheduling.md`), or whether a request
is *allowed* (that is `docs/reference/devices-admission.md`).

## `docs/reference/rdma-network-topology.md` (the NIC side of stage 2)

**Owns** — the `Devices.spec.interfaces` inventory and why enumeration starts at the interface rather
than the bus, the sysfs read discipline, `pciRootId` (the outermost bridge) against `pciSwitches`, the
three RDMA link states and why an unreadable file is never `failed`, the existential aggregation into
`rdma.capable`, `rdma.software`, the withhold-by-removal mechanism, the distance vocabulary's
unreachable levels, and the RDMA extended resources — the three keys and what a quantity means, the
mode judgment, the link gate into health, the NUMA hint, and what an allocation hands over.

**Never** — the accelerator side of the ledger (`docs/reference/devices-discovery.md`), how a node label reaches a
flavor selector (`docs/reference/devices-scheduling.md`), or the request rules an RDMA key obeys
(`docs/modules/devices/requests.md`). Cross-link all three from the reference zone.

## `docs/reference/rdma-metrics.md`

**Owns** — the 15 `gpustack_rdma_*` port metric families: the `gpustack_rdma_port_info` and
`gpustack_rdma_port_state` label keys and value vocabulary, the 13 cumulative counter families
with their source priorities and omission rules, the mutable-attribute isolation on `port_info`,
and the single-exporter selection on multi-vendor `Node`s.

**Never** — dashboards, scrape configuration, or alerting rules (`docs/operate/observability.md`
owns those) or interface inventory and link-state vocabulary
(`docs/reference/rdma-network-topology.md`).

**Pinned** — the families mirror `pkg/devicemanager/exporter/rdma_collector.go`; a family change
there is a re-read, not an edit from memory.

## `docs/reference/devices-scheduling.md` (stages 3–4)

**Owns** — `NodeFeatureReconciler` / `NodeCapacityReconciler`, the `.sliced.*` and `.partitioned.*`
capacity tables, per-vendor slice counts, presence-gating, the unit-spec default, the naming/grouping
scheme, the controller diagram, and the scheduling controllers' ownership split.

**Never** — the ledger's internals (`docs/reference/devices-discovery.md`) or gate behavior (`docs/reference/devices-admission.md`). Cross-link both.

## `docs/reference/topology-scheduling.md`

**Owns** — the topology discovery boundary, `TopologySource` source and ownership model, hierarchy
profiles, generated Kueue Topologies, TAS flavor and queue semantics, per-replica requests, the
64-flavor limit, and the fresh-queue and live-profile lifecycle boundaries.

**Never** — the commands and manifests an operator follows (`docs/modules/topology/operations.md`)
or the full `ModelDeployment` field contract (`docs/modules/model-deployment/configuration.md`). Link both.

## `docs/reference/devices-admission.md`

**Owns** — the five gates, the `Devices` ledger's role beneath them, the four-view status, capability
versus availability, the InstanceType / Instance / Pod webhook rules, running-instance stop, and the
deployed Kueue Configuration's known behaviors.

**Never** — the normative request contract itself. That is `docs/modules/devices/requests.md`; this page says
where each rule is *enforced*.

## `docs/operate/installation-modes.md`

**Owns** — chart mode vs image mode, `worker.disableApplications`, the exclusivity argument, the
`deviceManager.enabled` / `worker.enabled` switches, and the chart-versus-worker custom-resource
boundary.

**Never** — subchart vendoring mechanics (`docs/contribute/development.md`) or replica counts
(`docs/operate/high-availability.md`).

## `docs/operate/observability.md`

**Owns** — the per-module Grafana dashboard inventory (`forger`, `devices`, `instances`, `rdma`,
`kv-cache`, `model-deployment`, `model-delivery`), standalone Prometheus and Grafana enablement,
`scrapeWorkloads` toggle, `port-forward` access, `anonymousAuth` toggle, automatic `NetworkPolicy`
admission, and external Prometheus/Grafana scraping and dashboard import.

**Never** — exhaustive Prometheus exporter gauge catalogs (`docs/reference/instances-metrics.md`
and `docs/reference/rdma-metrics.md` own those off the public site) or Forger internals
(`docs/reference/model-deployment-forger-internals.md`).

## `docs/operate/external-device-plugins.md`

**Owns** — the cross-vendor contract for reusing an external device plugin: the cluster-wide and
per-manufacturer allocator switches, external shared mapping (Patterns A and B, the 10-share
contract, workload request rewriting, capacity conditions), external mode boundaries, and the
drain-and-switch runbook.

**Never** — the recorded end-to-end NVIDIA example
(`../../walkthroughs/devices/external-gpu-operator.md` owns that) or exhaustive chart-toggle
inventory (`../../operate/installation-modes.md` owns that).

## `docs/contribute/internals.md`

**Owns** — the contributor invariants: worker startup order, the two ensurers, the applications lock,
the gateway's hand-maintained mirror, the device-plugin generation/re-registration loop, the
per-manufacturer package split, the CGO bindings, the 63-character rule.

**Rule of thumb** — if breaking it produces a *silent* failure, it belongs here.

## `docs/modules/topology/operations.md`

**Owns** — choosing and enabling Topograph or a generic source, snapshot and credential examples,
webhook trust/RBAC/egress, AWS identity and IMDS requirements, requesting a level, live hierarchy
changes, inspection order, Pending diagnosis, and the temporary EKS validation environment and ownership
handoff or cleanup warning.

**Never** — re-explain why profiles split capacity or how each reconciler owns the Kueue chain; that
is `docs/reference/topology-scheduling.md` (off the public site — keep operator pending-diagnosis tasks inline here without linking into `docs/reference/`). Do not turn the temporary EKS environment into a benchmark.

## `docs/modules/kv-cache/backend.md`

**Owns** — the `KVCacheBackend` chain: managed and external deployment modes, leader and member responsibilities, the rendered
leader and member workloads, the admin surface the status is read from, the phase and condition
algebra, and the two operator surprises (capacity is observed rather than summed; shrinking a member
group discards that member's cache).

**Never** — the four-stage scheduling chain. This chain is its own; `docs/getting-started/architecture.md` links to it
in one clause and does not describe it.

## `docs/modules/kv-cache/leader.md`

**Owns** — the leader process end to end: the Deployment and ClusterIP Service and their two ports,
the replica ceiling and the clamp that survives a missing webhook, the update strategy per replica
count, the two probes and why they take different paths, the health document's four fields, and all
of leader election -- `leader.electionBackend`, `leader.memberAddressing`, the Lease, the image both
roles need, the per-role ServiceAccounts, and how a missing grant fails on each side.

**Never** — the member groups, the transport, the status algebra. Those stay on `backend.md`, which
links here. The leader page owns the leader configuration and operational limits.

## `docs/modules/kv-cache/local-disk-tier.md`

**Owns** — the `members[].localDisks` layer and disk-heavy node sizing end to end: the two halves
admission pairs, the rendering table, the bucket write unit and three bounds, eviction algebra and
refusals, host directory rules, immutability, the thin-segment/thick-tier manifest, and the
one-bucket `capacityPerMember` memory floor.

**Never** — the object the tier sits on. The leader, the member groups, the transport, the status
algebra and the growing/shrinking rules are `backend.md`'s.

## `docs/modules/kv-cache/pool.md`

**Owns** — the `KVCachePool` / `KVCachePoolBinding` pair: why they split by scope, the Binding as the
provisioning point, one Binding to one reuse domain, ceiling-versus-grant, the immutable `spec.domain`
fields, the quota policy file, the zero-mounted-members condition, and what a full quota actually does
(the store discards this domain's own objects; `overQuota` reports something else).

**Never** — how the store itself is run, scaled or observed. That is `backend.md`; this page names a
backend and links to it. And never the *enforcement* the Binding does not do: the one paragraph saying
it is a grant and not an isolation boundary belongs here, but the mechanism a real boundary would need
is not this page's to design.

## `docs/walkthroughs/kv-cache/shared-cache.md`

**Owns** — the ORDER, and nothing else: the four objects a working shared cache takes, one pasteable
manifest each, the check to run after each one, and the three configurations that read as working and
are not. It is the delivery surface for `KVCacheBackend` and `ModelDeployment` together, and the only
page that answers "what do I type first".

**Never** — a field's semantics. Every explanation here is one clause plus a link to the page that
owns it; a second account of `quota.ceiling` or of the snapshot's access modes is how the two drift
apart. If a paragraph here grows past a clause, it belongs on `backend.md`, `leader.md` or `pool.md`
and this page should link to it instead.

## `docs/modules/model-delivery/artifact.md`

**Owns** — the `ModelArtifact` contract across all sources (`huggingFace`, `modelScope`,
`persistentVolumeClaim`, and OCI `image`): resolution and revalidation, the manifest digest and its
patterns, image-volume delivery, version floors, double storage, kubelet image GC, registry mirrors,
how a `ModelDeployment` or an `Instance` consumes it under each delivery mode, claim placement, and
the weight identity in KV keys.

**Never** — anything about the deployment that mounts the artifact (that is
`docs/modules/model-deployment/configuration.md`, which keeps one pointer here and states nothing about the artifact
itself), or the node plugin's internals (`docs/reference/model-delivery-node-store.md`).

## `docs/modules/model-delivery/prefetch.md`

**Owns** — the prefetch family and node-to-node peer sync: `ModelStore` (pool policy, selector
overlap), `ModelStoreBinding` (budget grant, allowPinned, immutability), `ModelPrefetch` (placement,
warm-up `Pod` configuration, queue-name-label fact, budget projection, pin union, TTL), peer port,
token authentication, peer `NetworkPolicy`, in-stream checkpoint resume, and peer `source` metrics.

**Never** — the node plugin's field reference (`docs/reference/model-delivery-node-store.md`), the artifact sources
(`artifact.md`), or the pool layer's operational settings (`operations.md`).

## `docs/reference/model-delivery-node-store.md`

**Owns** — the `NodeModelStore` resource and the `model-manager` plugin behind it: every field and its
writer, the status guard, mount authorization, materialization, failure reasons, collection and
metrics.

**Never** — the administrator's procedure (values, Settings, watermarks, switching delivery,
upgrading, removing). That is `docs/modules/model-delivery/operations.md` (which keeps operator inspection and failure triage public without linking back into `docs/reference/`).

## `docs/reference/model-delivery-artifact-api.md`

**Owns** — the public APIs for `ModelArtifact` and `NodeModelStore`, the `progress` subresource
(aggregate, live, authorized, naming no node), the tenant Role, and the GPUStack server capability
map.

**Never** — what the underlying fields mean. A view's semantics live on `docs/modules/model-delivery/artifact.md` and
`docs/reference/model-delivery-node-store.md`; this page says how they are read and by whom.

## `docs/modules/model-delivery/remote.md`

**Owns** — remote weight delivery: the `Require` and `Prefer` policies and their fallback rules,
source preparation (the prefetch `source` opt-in and the `ModelStoreBinding` `sourceMemory`
grant), the metadata-only mount, model-transfer session credentials, control and payload networks, the
remote status view, and its troubleshooting and rollback.

**Never** — the per-engine adapter qualification state (`engine-versions.md` owns that table), the
artifact identity a source serves (`artifact.md`), or the node cache's own operations
(`operations.md`); support status stays a pointer to the hardware acceptance gates.

## `docs/modules/model-delivery/operations.md`

**Owns** — the administrator's procedure for node delivery: enabling the plugin, its configuration
layers, reading a node, the watermark cap against kubelet's thresholds, switching delivery, where
replicas land and turning the placement preference off, the upgrade notes, and removing the cache.

**Rule** — a page with a `## Verify` block states the expected output of every command in it. Unlike
other runbooks, this page is not line-cap exempt — split it if it grows past the cap.

## `docs/modules/model-deployment/configuration.md`

**Owns** — the `ModelDeployment` contract: the inherited reuse domain, the three override tiers, the
owned-key table, the runner-image formula, prefill/decode pairing, the topology-placement field
contract, and what turns a replica over.

**Never** — the artifact it mounts (one pointer to `artifact.md`), the exhaustive drain protocol
(`docs/reference/model-deployment-shutdown.md`), the router's own behavior (`routing.md`), or the
exhaustive condition catalog (`docs/reference/model-deployment-status.md`). Public operator tasks stay inline on public owners; never link from a public page into `docs/reference/`.

## `docs/reference/model-deployment-parameters.md`

**Owns** — complete parameter injection, ownership and defaulting lookup tables across engines,
routers, sidecars and model-transfer.

**Never** — narrative deployment lifecycle or rollout rules; keep those on `docs/modules/model-deployment/configuration.md`
and `docs/modules/model-deployment/prefill-decode.md`.

## `docs/modules/model-deployment/scaling-benchmark.md`

**Owns** — the measured H100 replica-scaling comparison: algorithm settings, two-wave GPU budgets,
phase latency and throughput, request errors, scale-out timing and captured retirement limits.

**Never** — algorithm field contracts (`scaling.md`) or an unmeasured zero-interruption guarantee.
Keep failed configurations and incomplete lifecycle observations explicit.

## `docs/reference/model-deployment-scaling-simulation.md`

**Owns** — the deterministic local three-algorithm scaler comparison: the fixture and its seeds,
the measured request outcomes, the adjustment-dynamics timelines, and the reading rules that
separate true timestamp-derived latencies from per-step approximations.

**Never** — the scaler field contracts (`docs/modules/model-deployment/scaling.md`), the measured H100 numbers and lifecycle
limits (`docs/modules/model-deployment/scaling-benchmark.md`), or any hardware or tuning claim. Link each from the reference zone.

## `docs/modules/model-deployment/prefill-decode.md`

**Owns** — what pairs a prefill role with a decode role: the connector each engine and router
renders, the router block and its fields, the direct transfer's transport, roles on different
hardware, and a role's own Service.

**Never** — the deployment-level contract around the pair (`configuration.md`), the KV cache path's
transport (`../kv-cache/backend.md`), the measured disaggregated-versus-aggregated numbers
(`prefill-decode-benchmark.md`), or the standalone CPU `Tokenize` role contract
(`disaggregated-tokenization.md`); this page owns the P/D path and keeps only the *TPD*
`--enable-scale-out` exemption pointer.

## `docs/modules/model-deployment/prefill-decode-benchmark.md`

**Owns** — the measured comparison of disaggregated prefill/decode serving against an equal-GPU
aggregated group across uniform prompt/decode cells and mixed short-chat plus long-prompt burst
traffic: TTFT, TPOT, ITL tail jitter, throughput, and the conditions under which P/D disaggregation
helps or hurts.

**Never** — the connector or router configuration contract (`prefill-decode.md` owns that).

## `docs/modules/model-deployment/encode-prefill-decode.md`

**Owns** — three-role (`Encode`, `Prefill`, `Decode`) multimodal disaggregation: the admitted
platform/engine/router matrix, encoder-cache connectors (`ECCPUConnector` over NIXL and
`ECExampleConnector` over a shared RWX PVC), `roles[].additionalVolumes[].persistentVolumeClaim`
pairing rules, soft co-location affinity (`Prefill`↔`Decode` weight 100, `Encode`↔`Prefill` weight 50),
and the bounded 240s encoder drain window.

**Never** — the two-role KV cache path (`prefill-decode.md` owns that), the CPU-only `Tokenize`
role across *TS*, *TPD*, and *TEPD* (`disaggregated-tokenization.md` owns that), the measured
comparison of three configurations latency and throughput numbers
(`encode-prefill-decode-benchmark.md` owns those), or the live walkthrough sequence
(`../../walkthroughs/model-deployment/encode-prefill-decode.md`).

## `docs/modules/model-deployment/encode-prefill-decode-benchmark.md`

**Owns** — the measured comparison of aggregated, prefill/decode and EPD serving: time to first
token, time per output token, end-to-end latency and throughput at each concurrency, the hardware,
model and workload behind the numbers, the conditions under which EPD helps, and the limits of the
run that produced them.

**Never** — the connector each topology renders (`encode-prefill-decode.md` and `prefill-decode.md` own those),
the admission rules that admit a configuration, or the equal 3-GPU *EPD* versus *TEPD* benchmark
comparison (`disaggregated-tokenization-benchmark.md` owns that). A number stated here as a
measurement must not restate as a guarantee, and a row the run did not exercise stays unverified
wherever it is already marked so.

## `docs/modules/model-deployment/disaggregated-tokenization.md`

**Owns** — CPU-only `kind: Tokenize` disaggregated tokenization across *TS*, *TPD*, and *TEPD*:
role configuration, optional CPU image/version overrides, `SGLang` take-over command, metadata-only
CSI model artifact delivery, `llm-d-router` `/v1/*/render` and `forward-prompt-token-ids` request
flow, admission rules, reciprocal `Tokenize`↔router soft affinity, `status.roleSummary` `T`-first
ordering, bounded retirement, `ModelDeploymentScaler`/`ModelDeploymentForger` exclusion, downgrade
deletion prerequisites, and upstream limitations.

**Never** — base `ModelDeployment` field contracts (`configuration.md`), router selector hygiene or
router image floors (`routing.md`), engine compatibility matrices (`engine-versions.md`), three-role
*EPD* connector contracts (`encode-prefill-decode.md`), the equal 3-GPU *EPD* versus *TEPD*
measurements (`disaggregated-tokenization-benchmark.md`), or exhaustive wire/flag/refusal tables
(the `ModelDeployment` contracts under `docs/reference/` own those off the public site).

## `docs/modules/model-deployment/disaggregated-tokenization-benchmark.md`

**Owns** — the measured 4 × NVIDIA L40S equal 3-GPU cross-node TCP comparison of *EPD* (`1R1E1P1D`)
and *TEPD* (`1R2T1E1P1D`) across Suites 1–4 (multimodal context scaling, mixed vision and decode,
repeated images, long-context text), stage completion/render verification counts, EPP telemetry,
and measurement boundaries (including the cold-cache `8k` `c=4` re-run and unmeasured *TPD*, *TS*,
and *RDMA* runs).

**Never** — the `Tokenize` role, router, or admission contract (`disaggregated-tokenization.md`
owns that), or the H100 *EPD* TCP/InfiniBand RDMA benchmark comparison
(`encode-prefill-decode-benchmark.md` owns that).

## `docs/modules/model-deployment/elastic-ep.md`

**Owns** — the Elastic EP (`runtimeControl.parameters["elastic.dataParallelWidth"]`) profile contract: how an expert-parallel collective resizes its data-parallel
width in place, the master/worker Ray topology, status conditions during resize, and when a spec change
falls back to a rolling replacement.

**Never** — the live walkthrough sequence (`../../walkthroughs/model-deployment/elastic-ep.md`) or the
measured pre/during/post-resize latency and throughput tables (`elastic-ep-benchmark.md`).

## `docs/modules/model-deployment/elastic-ep-benchmark.md`

**Owns** — the measured pre-resize (`width=2`), live-resize window (`2 -> 4`), and post-resize
(`width=4`) performance of an expert-parallel collective, including resize phase durations, surviving
pod stability, and the interconnect conditions under which widening EP helps or hurts.

**Never** — the `elastic.dataParallelWidth` field contract (`elastic-ep.md` owns that).

## `docs/modules/model-deployment/external-dp.md`

**Owns** — the External DP deployment pattern (`replicas[].size >= 2` with `--data-parallel-size` /
`--dp-size` and `--enable-expert-parallel` / `--ep-size`): per-rank HTTP endpoints, router fan-out,
status reporting (`loadBalance: External`), and failure domain boundaries.

**Never** — the live walkthrough sequence (`../../walkthroughs/model-deployment/external-dp.md`) or the
measured External DP versus wide TP comparison (`external-dp-benchmark.md`).

## `docs/modules/model-deployment/external-dp-benchmark.md`

**Owns** — the measured comparison of External DP per-rank serving against a monolithic wide
tensor-parallel group on the same total GPU budget, including per-rank router distribution, KV cache
capacity, and the interconnect/KV-pressure crossover.

**Never** — the External DP configuration contract (`external-dp.md` owns that).

## `docs/modules/model-deployment/forger.md`

**Owns** — `ModelDeploymentForger` (`mdf`), `ModelKernelArtifact` (`mkart`), and
`ModelDeploymentForgerStateArtifact` (`mdfsa`) operator configuration and workflow:
`ObserveOnly` / `Shadow` / `Active` modes, `sandbox` runner, knowledge packs, opt-in network
egress, campaign state, async OCI registry export, canary SLO rollout and coexistence, day-2
operations, upgrade/downgrade steps, single-GPU operator scope (including M2 `moe_grouped_gemm`
and capability-gated `fp8_block_scaled_gemm`), and troubleshooting.

**Never** — canonical `LocalKernelKey` hashing, FlashInfer Trace or `snapshot-manifest.json`
schemas, 4-stage `ForgeSandbox` container plumbing, PSA security context fields, `/gpustack/v1/probe`
wire codes, `/ingest/v1/trees` token verification, `forger-state-attestation` fields,
`registryExports[]` field tables, raw Prometheus metric names, or `NodeModelStore.spec.pinned` tier
arithmetic (`docs/reference/model-deployment-forger-internals.md` owns those off the public site).

## `docs/modules/model-deployment/routing.md`

**Owns** — which replica each managed router picks and how to switch its policy.

**Pinned** — its defaults and `--policy` values are read from each router's source at the version
`pack/llm-router/Dockerfile` pins, so bumping one of those `ARG`s is a re-read of that page.

## `docs/reference/model-deployment-metrics.md`

**Owns** — the structured metrics subresource: which series each field reads per engine, role and
router, windowed cache hits, and the Pod scrape annotations.

**Never** — the exporter's own gauges (`docs/reference/instances-metrics.md` owns the exporter side).

## `docs/reference/model-deployment-status.md`

**Owns** — what each `ModelDeployment` status condition and published field means, and how to read
them when a deployment misbehaves.

**Never** — the lifecycle rules the conditions report (`docs/modules/model-deployment/configuration.md` owns those).

## `docs/reference/model-deployment-shutdown.md`

**Owns** — the drain window and what a replica does between its Pod's delete and its engine's exit,
including what it does not cover.

**Never** — what turns a replica over in the first place. That stays on `docs/modules/model-deployment/configuration.md`.

## `docs/modules/model-deployment/engine-versions.md`

**Owns** — the lowest engine release each deployment configuration has been run with, the Mooncake client its
runner image carries, the store line it needs, and which transport each engine can use on each path.

**Rule** — the one place an engine's minimum is stated. A paragraph elsewhere that explains why a
release below it fails is collapsed into a link to it, not kept beside it.

## `docs/modules/devices/requests.md`

**Owns** — the normative contract: the two families, every resource key, a worked example per family,
the seven request rules with an accepted and a rejected example each, the `Instance` API form,
pre-release breaks, limitations, and the RDMA keys' request rules — the keys sitting outside the
family rules, the same-container requirement and the TopologyManager prerequisite for co-location.

**Not** — what a quantity of an RDMA key means, how many tokens an endpoint carries, or which
allocation mode a key belongs to. That is the mechanism, and `docs/reference/rdma-network-topology.md` owns it. Both pages name the three keys, because a reader here needs them to write a
request, but this page's table says only what a request asks for — keep this
one to the one column that is the request contract, without linking from this public page into `docs/reference/`.

**Not** — what each TopologyManager policy does with a hint. `docs/modules/devices/preflight.md` owns
that, beside the report that says which policy a node runs; this page states the prerequisite and
links there.

**Not** — how many RDMA endpoints to ask for beside N accelerators, or how to configure a node so
the two align. That is a how-to and `docs/modules/rdma/operations.md` owns it; a contract page states the
rules and does not teach.

**Never** — implementation internals (`docs/reference/devices-admission.md` owns gate internals off the public site; keep operator refusal versus pending symptoms inline here).

## `docs/walkthroughs/devices/scheduling.md`

**Owns** — recorded runs with real `kubectl` output and before/after comparisons.

**Rule** — every command and every output is real, captured from a live cluster; node names are
genericized. Never hand-write plausible output.

## `docs/reference/settings.md`

**Owns** — the `Setting` catalog and every `GPUSTACK_*` variable, including the
per-manufacturer overrides and vendor toolkit paths.

## `docs/getting-started/vendor-prerequisites.md`

**Owns** — the unified Third-Party Dependencies table (NFD, Kueue, Topograph, Mooncake, CSI, serving
engines, vendor drivers); what to install on a node before GPUStack, per manufacturer; which of a
vendor GPU Operator's components conflict with GPUStack's components and the switch that turns each
off; what to change when one is already installed (a pointer to the
external device-plugin runbook, `docs/operate/external-device-plugins.md`).

**Never** — how GPUStack's allocator picks or renders a channel (device discovery owns that), the
`GPUSTACK_*` variable that names one (settings owns it), or a vendor's own install procedure beyond
the values this operator needs changed. Link, do not restate a vendor's chart.

**Pinned** — the injection table comes from each allocator's device set
(`pkg/devicemanager/allocator/*/deviceplugin.go`); re-check it when an allocator changes what it
injects. Every section names the vendor product version its statements were read against — move that
version only together with a re-reading.

## `docs/contribute/development.md`

**Owns** — make targets, the chart targets, vendored subcharts and how to patch one, commit-message
rules, running a single test, runtime log verbosity, API groups and code generation, patched
dependencies, local site commands, Pages publication, version retention and translation setup.

## Runbooks under `docs/modules/` and `docs/operate/`

**Owns** — administrator procedures: what to run, in what order, and how to verify. Today: high
availability, `preflight.md` — the one-container run that says what a bare node can detect, slice and
manage — the NVIDIA MIG runbook, and `thead-mig.md` — MIG is T-Head's own word for its
partitioning, as `hgml.GetMigMode()` and the `alibabacloud.com/ppu.partitioned.mig-<profile>` key both
show, so the page is named for it too. And `docs/modules/rdma/operations.md`, which is a how-to on both sides of one
workflow: the request a workload writes, and the kubelet policy an administrator sets so that
request aligns — split apart, each half reads as a guarantee the other half withholds. The model
cache's runbook lives with its domain, at `docs/modules/model-delivery/operations.md`.

**Rule** — a page with a `## Verify` block states the expected output of every command in it. These
pages are exempt from the line cap: a runbook is as long as the hardware makes it.

## `docs/operate/migration/*.md`

**Owns** — version-to-version upgrade paths, what changes permanently, and the recovery when it goes
wrong.

**Rule** — a migration page is written once and then only corrected. It describes a historical
transition, so do not "modernize" its version numbers.

## `docs/modules/instances/{_index,configuration,operations}.md`

**Owns** — the user-facing `Instance` workspace lifecycle split along the standard module skeleton:
`_index.md` owns overview, flow diagram, `InstanceType` / `InstanceTypeFlavor` pool selection,
`spec.unitResources` sizing/overcommit/upgrade immutability, and quickstart; `configuration.md` owns
resource requests, node pinning (`spec.nodeName`), `InstanceSSHPublicKey` + unified single-container
`gpustack-sshd`,
`InstanceImagePullSecret`, `ephemeral` / `InstancePersistentVolume` (StorageClass, NFS, S3) /
`additionalVolumes` / `ModelArtifact` (`PVC`, `Node`, `Image`) volumes, and custom `InstanceType`
authoring; `operations.md` owns `spec.stop` + persistent NodePort `Service` lifecycle,
`instance-isolation-pod-cidrs` `NetworkPolicy` isolation, `metrics`/`log`/`events` subresources, and
Pending troubleshooting.

**Never** — exhaustive Prometheus exporter gauge definitions or 12-vendor preset tables (those belong
to `docs/reference/instances-metrics.md` and `docs/reference/instance-type-unit-resources.md`).

## `docs/reference/*.md`

**Owns** — flat LLM lookup tables, mechanical contracts, API matrices, telemetry catalogs, raw
captures and simulations, off the human HTML site and exported as `/reference/*.md` via `/llms.txt`.
Today: the hub (`docs/reference/README.md`), the per-product unit-resources presets
(`docs/reference/instance-type-unit-resources.md`), every command the binary offers with its flags
and exit codes (`docs/reference/commands.md`), runtime settings (`docs/reference/settings.md`),
KV cache Pod injection (`docs/reference/kv-cache-injection.md`), Instance utilization metrics
(`docs/reference/instances-metrics.md`), the `<module>-<topic>.md` mechanical contracts above, and
the seven extracted reference appendices below:

- `docs/reference/ascend-a5-matrix.md` — single canonical Ascend A5 UB/UBG/UBoE/Host RoCE rendering,
  ranktable, conditional host mount and scenario matrix deduplicated across `vendor-prerequisites.md`,
  `devices/preflight.md`, `kv-cache/backend.md`, `model-delivery/remote.md` and
  `model-deployment/prefill-decode.md`.
- `docs/reference/devices-mig-transcripts.md` — verbatim three-configuration H100 MIG capture
  extracted from `docs/modules/devices/nvidia-mig.md` (which keeps operational steps, capacity
  accounting and verification summary).
- `docs/reference/devices-scheduling-capture.md` — raw multi-object `kubectl` YAML capture archive
  extracted from `docs/walkthroughs/devices/scheduling.md` (which keeps the reproducible walkthrough,
  concise excerpts and `unitResources` sizing guidance).
- `docs/reference/kv-cache-backend-internals.md` — exhaustive Mooncake rendering, env/argv mapping,
  fabric privilege derivation, full condition catalog and teardown mechanics extracted from
  `docs/modules/kv-cache/backend.md`.
- `docs/reference/model-delivery-remote-internals.md` — source-memory arithmetic walkthroughs,
  manifest/journal bounds, reader session protocol, ModelExpress injected environment and raw
  benchmark host budgets extracted from `docs/modules/model-delivery/remote.md`.
- `docs/reference/model-deployment-internals.md` — `Pod` label/annotation metadata, exhaustive
  operator-owned key matrix, render-version upgrade mechanics, full refusal catalog and Ascend
  transfer port formulas extracted from `docs/modules/model-deployment/configuration.md`.
- `docs/reference/model-deployment-scaling-internals.md` — capacity-prior catalog schema,
  whole-unit disaggregated math, identity normalization, persistence internals, full status schemas
  and local synthetic evaluation bounds extracted from `docs/modules/model-deployment/scaling.md`.
- `docs/reference/model-deployment-forger-internals.md` — `LocalKernelKey` grammar, M2 operator
  rules, FlashInfer Trace and `snapshot-manifest.json` schemas, `ForgeSandbox` container pipeline
  and Pod contract, knowledge packs, `/gpustack/v1/probe` and kernel loader contracts,
  `/ingest/v1/trees` security chain, state attestation and generation clauses, registry export
  pipeline and schemas, SLO canary/reopen contract, store-local CSI isolation, 3-voice
  `NodeModelStore.spec.pinned` union, condition/event catalog, and billing/live metrics wire
  contracts.

**Not** — `docs/reference/commands.md` states what a flag does, not when to reach for the command. The procedure a
one-shot belongs to lives on its operator page (`docs/modules/devices/preflight.md` for `device-manager
preflight`), and the reference row links to it rather than restating it.

**Pinned** — `docs/reference/kv-cache-injection.md` carries per-engine facts read from engine source at named
versions. Those rows go stale silently when an engine ships a new build, so a change there is a
re-read rather than an edit; the same facts are mirrored in `pkg/worker/kvcache/inject/engine.go`,
which carries the line numbers to re-read from.

`docs/reference/instance-type-unit-resources.md` records the product rows from
`pkg/nodefeature/unit_resources_preset.yaml`; compare both when either changes. `docs/reference/commands.md` has no test behind it: its flag tables
are only as true as the last person who ran `--help`, so change a flag and change the row in the same
commit.

**Rule** — flat directory (`docs/reference/*.md`, zero subdirectories), `<= H3` depth, opening
evidence label (`contract`, `recorded capture`, or `synthetic simulation`), `**See also**` footer
without `**Next**`, and exempt from the ten-`##` cap. Public pages never link into `docs/reference/`.

## `specs/` — engineering records

Decision records, motivation, alternatives, task breakdowns and build logs live there. Docs state the
resulting rule. Never edit a spec to reflect a later change, and never update a spec's references when
a doc moves — a spec is a record of what was true when it was written.

A reader-documentation cleanup may add missing implementation notes to the existing owning spec.
Keep the original design, task status and historical evidence intact; identify source-confirmed
behavior separately from measurements and proposals. This preserves technical material removed from
a guide without rewriting the decision it records.

A **correction** is another exception, and `docs/contribute/development.md` defines it: an in-place edit is
allowed when evidence proves a claim wrong while the shipped design stands, and a bug fix's
supersession is recorded that way because it has no new spec to be recorded in. Both are marked
`**Corrected after shipping.**`. A spec naming another spec by file name is the case that forces one:
when that file leaves the tree the name resolves to nothing, and leaving it alone preserves a pointer
rather than a record.

## `docs/walkthroughs/devices/external-gpu-operator.md`

**Owns** — the end-to-end procedure and captured outputs for reusing NVIDIA GPU Operator's
`nvidia-device-plugin` with GPUStack Operator (`deviceManager.enabled=true` plus
`allocator.accelerator.enabled=false` or `global.manufacturers.nvidia.allocator.enabled=false`),
including `nvidia.com/gpu.deploy.operands=false` removal, unified single-container SSH GPU
`Instance` verification, Pattern A (`renameByDefault: true`) coexistence, and Pattern B
shared-only switching.

**Never** — the cross-vendor external-plugin contract or general mode-switching policy
(`../../operate/external-device-plugins.md` owns those) or exhaustive
chart-toggle reference (`../../operate/installation-modes.md`).

## `docs/walkthroughs/model-deployment/scaling.md`

**Owns** — configuring and observing a `ModelDeploymentScaler`: Shadow then Active, algorithm
replacement, EPD role ratios, live load, replica readiness, retirement and application cleanup.

**Never** — the normative scaling contract (`../../modules/model-deployment/scaling.md`) or
the full measurement tables (`../../modules/model-deployment/scaling-benchmark.md`). Distinguish
reusable manifests from captured single-role lifecycle evidence.

## `docs/walkthroughs/model-deployment/elastic-ep.md`

**Owns** — the user sequence for elastic TP2/DP2→4 expansion, captured CR output,
short inference checks, log inspection, and application release. Distinguishes independent replicas
from an elastic collective and states which path was measured.

**Never** — private engine code, raw infrastructure identities, or broad support claims inferred from
one runtime configuration. The Elastic EP guide owns the profile contract; the resize spec owns design analysis.

## `docs/walkthroughs/model-deployment/external-dp.md`

**Owns** — the fixed External DP serving sequence, minimum argument dependencies, captured CR output,
per-rank inference checks, Router coverage limits, and application cleanup. Links shared model prefetch steps.

**Never** — imply online collective resize from fixed-group inference, or claim all ranks receive Router
traffic from HTTP success alone. P/D combinations remain with their owning guide and follow-up issue.

## `docs/walkthroughs/model-deployment/encode-prefill-decode.md`

**Owns** — the recorded three-role EPD deployment sequence (`Encode`, `Prefill`, `Decode` fronted by
`llm-d-router`), captured CR/Pod/Service/Workload output, rendered connector and router ConfigMap
snippets, multimodal chat completion check, and application release.

**Never** — the normative admission matrix or connector contract (`../../modules/model-deployment/encode-prefill-decode.md`
owns those) or the multi-concurrency benchmark comparison (`../../modules/model-deployment/encode-prefill-decode-benchmark.md`).

## `docs/walkthroughs/model-delivery/prefetch.md`

**Owns** — the shared model preparation example, its fixed model revision and captured artifact,
prefetch, and node-store output. Model-serving walkthroughs link here before creating workloads.

## `docs/walkthroughs/_index.md`

**Owns** — the walkthrough entry point, module choices, and multi-module configuration linkages
(for example, combining `ModelArtifact`, `ModelPrefetch`, `KVCachePoolBinding`, `ModelDeployment`,
and `ModelDeploymentScaler`). Each capability module under `docs/modules/<module>/` covers its four
functional areas (`Overview`, `Configuration`, `Operations`, `Troubleshooting`) and links here for
cross-module examples.

`docs/reference/devices-scheduling.md` owns `AcceleratorType` and shared pool queue identity.
`docs/modules/model-deployment/configuration.md` owns role resources and CPU-only scheduling.
