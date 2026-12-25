# Spec: Disaggregated Tokenization Documentation and Benchmark Split

Status: Building
Type: Feature

## Summary

Split disaggregated tokenization (`kind: Tokenize`) documentation and benchmark measurements out of
the *encode/prefill/decode (EPD)* guides into a standalone capability page and child benchmark page
under `docs/modules/model-deployment/`.
Commit `faa3f5f8b` (#1030) landed the `Tokenize` role across *TEPD*, *TPD*, and *TS* shapes, but
folded its configuration into `encode-prefill-decode.md`, duplicated rules in `configuration.md`,
appended a 4 × L40S *EPD* vs *TEPD* benchmark onto the H100 `encode-prefill-decode-benchmark.md`,
and omitted site navigation, SVG diagrams, page-map entries, and `docs/reference/` contracts.
This change restores pure *EPD* documentation, establishes `Disaggregated Tokenization` and its
child `Benchmark` as first-class site pages matching sibling topologies, deduplicates cross-page
references (including *TPD* coverage in `prefill-decode.md`), and brings the LLM reference zone in
sync with the shipped implementation.

## Motivation

### Goals

1. Give platform administrators a dedicated `Disaggregated Tokenization` guide under `Model
   Deployment` covering *TS* (`Tokenize` + `Server`), *TPD* (`Tokenize` + `Prefill` + `Decode`),
   and *TEPD* (`Tokenize` + `Encode` + `Prefill` + `Decode`) with an accessible architecture
   diagram, role configuration, routing behavior, placement, operations, and limitations.
2. Give operators and evaluators a dedicated `Disaggregated Tokenization Benchmark` child page that
   presents the captured 4 × L40S equal 3-GPU *EPD* vs *TEPD* comparison (4 suites, 19 cells, 308
   requests per configuration) using the exact sibling benchmark structure, light/dark WCAG-AA SVG
   charts, and style rules.
3. Restore `encode-prefill-decode.md` and `encode-prefill-decode-benchmark.md` to pure three-role
   *EPD* configuration and H100 *EPD* measurements without breaking their existing URLs or H1s.
4. Eliminate duplicated rules across `configuration.md`, `encode-prefill-decode.md`,
   `prefill-decode.md`, `routing.md`, and `engine-versions.md`, and document the *TPD*
   `--enable-scale-out` exemption in `prefill-decode.md`.
5. Register both new pages in `site/data/navigation.yaml`, `docs/README.md`, `docs/modules/model-deployment/_index.md`,
   and `.agents/skills/gpustack-operator-docs/references/page-map.md`, and sync `Tokenize` code
   contracts into `docs/reference/model-deployment-*.md` and `docs/reference/README.md`.

Target users:

- Platform administrators configuring disaggregated *TS*, *TPD*, or *TEPD* `ModelDeployment`
  workloads on the documentation site.
- Architects and operators evaluating disaggregated tokenization trade-offs from benchmark charts
  and telemetry.
- Coding agents and integrators reading `/llms.txt` and `docs/reference/*.md` for exact `Tokenize`
  parameters, status, metrics, shutdown, and admission contracts.
- Maintainers enforcing single-source-of-truth documentation ownership across the three zones.

Success criteria:

- `Disaggregated Tokenization` and its child `Benchmark` appear in the `Model Deployment` sidebar
  immediately after `Encode, Prefill and Decode`, matching sibling topology and benchmark structure.
- Every `Tokenize` fact has one canonical public owner (`disaggregated-tokenization.md`, with
  router mechanics in `routing.md` and version floors in `engine-versions.md`) and one canonical
  benchmark owner (`disaggregated-tokenization-benchmark.md`).
- `encode-prefill-decode.md` and `encode-prefill-decode-benchmark.md` keep their existing filenames
  and H1 titles and contain zero standalone `Tokenize` configuration sections or L40S *TEPD* tables.
- All new SVG diagrams and benchmark charts render cleanly in light and dark themes with accessible
  `<title>` and `<desc>` metadata and matching hidden Mermaid comments for flow diagrams.
- `docs/reference/model-deployment-*.md` and `docs/reference/README.md` reflect all shipped
  `Tokenize` contracts verified against `pkg/worker/`.
- `make lint docs`, `check-docs.sh --report` (zero warnings on touched pages), and
  `SITE_BASE_URL=https://docs.gpustack.ai/gpustack-operator/main/ make site` succeed with zero
  errors.

### Non-Goals

- Renaming `encode-prefill-decode.md` or `encode-prefill-decode-benchmark.md` to
  `Disaggregated Encode`. `Encode` is admitted only as the `Encode` + `Prefill` + `Decode` triad
  (never beside `Server`), and renaming breaks published URLs across 21 repository files.
- Running new live-cluster GPU benchmarks for standalone *TPD* (2-GPU) or *TS* configurations.
  Those configurations are recorded explicitly as unmeasured in `Limitations`.
- Adding a `docs/walkthroughs/model-deployment/disaggregated-tokenization.md` walkthrough.
  Walkthroughs require verbatim live-cluster `kubectl` captures and must not fabricate output.
- Modifying Go controller, webhook, router, or API code under `api/` or `pkg/`.
- Editing generated chart documentation (`deploy/gpustack-operator/chart/README.md`).

## Proposal

Establish `Disaggregated Tokenization` as a top-level capability guide under `Model Deployment`
(`docs/modules/model-deployment/disaggregated-tokenization.md`) with a subordinate `Benchmark` page
(`docs/modules/model-deployment/disaggregated-tokenization-benchmark.md`), placed directly after
`Encode, Prefill and Decode` in site navigation.

The split separates two orthogonal disaggregation axes:

- **Encoder disaggregation** (`Encode, Prefill and Decode`): fixed three-role multimodal topology
  (`Encode` + `Prefill` + `Decode`) with encoder-cache connectors and H100 TCP/RDMA benchmarks.
- **Disaggregated tokenization** (`Disaggregated Tokenization`): CPU-only `Tokenize` stage that
  composes across *TS*, *TPD*, and *TEPD* behind a managed router, backed by its own L40S *EPD* vs
  *TEPD* benchmark and charts.

This mirrors how Cloudflare's TEPD architecture
([Cloudflare TEPD blog](https://blog.cloudflare.com/tepd-disaggregation/), December 23, 2026)
separates tokenizer disaggregation from vision-encoder disaggregation, while stating only GPUStack
Operator's verified `vllm launch render` + `llm-d-router` `v1.1.0` behavior and explicit upstream
limits.

### User Stories

#### Story 1
As a platform administrator configuring `ModelDeployment`, I want a dedicated `Disaggregated
Tokenization` page under `Model Deployment` covering *TEPD*, *TPD*, and *TS* manifests, routing
flow, constraints, and an architecture diagram, so that I do not mistake `Tokenize` as *EPD*-only
and can configure *TPD* or *TEPD* directly.

#### Story 2
As a platform administrator evaluating disaggregated tokenization, I want a dedicated `Benchmark`
child page under `Disaggregated Tokenization` following the same `Summary` (`Benefits` /
`Trade-offs`), `Environment`, SVG-charted `Results`, `Verification`, and `Limitations` structure as
sibling benchmark pages, so that I can assess the 4 × L40S *EPD* vs *TEPD* data cleanly without
mixing it into the H100 *EPD* benchmark.

#### Story 3
As a documentation maintainer, I want all related public guides, site navigation, `docs/README.md`,
`page-map.md`, and `docs/reference/` contracts to share a single source of truth and pass
`make lint docs`, so that page boundaries stay clean and future updates do not drift.

### Core Features & Acceptance Criteria

**F1. Standalone Disaggregated Tokenization configuration guide.**
Create `docs/modules/model-deployment/disaggregated-tokenization.md` and its flow diagram
`docs/assets/diagrams/model-deployment-disaggregated-tokenization.svg`.
Acceptance:

- H1 is `Disaggregated Tokenization`; sidebar label is `Disaggregated Tokenization`.
- Page follows the serving-topology archetype (`<= 8` content `##` headings, `H1`–`H3` ceiling,
  every H2–H3 `<= 4` words and `<= 32` visible chars, `## Contents`, `**See also**`, `**Next**`).
- Opens with an intro covering *TS*, *TPD*, and *TEPD*, plus a light/dark WCAG-AA SVG flowchart and
  paired hidden Mermaid comment (`->` / `..>`) showing `Tokenize` (`vllm launch render`) beside
  `llm-d-router` for both text-only (*TPD*/*TS* and *TEPD* text path with `prompt_token_ids`
  forwarding) and multimodal (*TEPD* through *Encode* → *Prefill* → *Decode*).
- `## Configuration` shows complete Pretty YAML examples with full resource headers for *TPD* and
  *TEPD* (plus *TS* role-shape guidance), CPU-only resource sizing, optional CPU `roles[].image` +
  `roles[].engineVersion` override, `SGLang` take-over (`roles[].command`), and `model.artifactRef`
  metadata-only CSI delivery (`Node` / `Remote` vs `Engine` / `PVC` / `Image`).
- Covers admission rules, request flow (`token-producer`, `forward-prompt-token-ids`,
  `--forward-prompt-token-ids`, single-Pod DP `precise-prefix-cache-producer` vs multi-Pod DP
  `approx-prefix-cache-producer`, `--enable-scale-out` removal on GPU roles), operations (reciprocal
  `Tokenize` ↔ Router weight-50 soft hostname affinity, `status.roleSummary` `T`-first ordering,
  `RoleKindsReady`, bounded retirement window, manual scaling / `ModelDeploymentScaler` exclusion,
  downgrade deletion prerequisite), and limitations (non-`llm-d-router` idle behavior, `Encode`
  still called on warm multimodal KV prefixes, multimodal `prompt_token_ids` skip, `@` refusal in
  `spec.model.name` on single-Pod DP *TEPD*, tokenizer/chat-template/LoRA flag parity).
- Ends with a concise `## Results` section linking to `disaggregated-tokenization-benchmark.md`.
- Contains zero links into `docs/reference/` or `docs/contribute/`.

**F2. Standalone Disaggregated Tokenization Benchmark page and SVG charts.**
Create `docs/modules/model-deployment/disaggregated-tokenization-benchmark.md` and accessible
light/dark WCAG-AA SVG charts under `docs/assets/diagrams/` (covering Suite 1 multimodal context
scaling and Suite 4 long-context text).
Acceptance:

- H1 is `Disaggregated Tokenization Benchmark`; child sidebar label is `Benchmark`.
- Follows the sibling benchmark archetype: opening honest trade-off summary → `## Contents` →
  `## Summary` (`**Choose *TEPD***` / `**Choose *EPD***`, `### Benefits`, `### Trade-offs`) →
  `## Environment` (cluster/hardware/runner/router/model table, role-configuration comparison table,
  workload definitions, measurement method) → `## Results` (`### Suite 1: Multimodal context
  scaling`, `### Suite 2: Mixed vision and decode`, `### Suite 3: Repeated images`, `### Suite 4:
  Long-context text`) → `## Verification` (stage completion/render counts table, decode sidecar
  paths, EPP telemetry) → `## Limitations`.
- Preserves all 19 captured cells (308/308 requests per configuration, zero errors) at exact
  measured precision with bold highlights matching sibling benchmark conventions.
- Replaces banned terminology (`arm` → `configuration`) and obeys all formatting rules (`×`, `→`,
  number-unit spacing, italicized serving terms, kind plurals).
- Every SVG chart uses the repository light/dark CSS token palette, includes `<title>` and `<desc>`,
  axis titles with units, legends, and a one-sentence delta takeaway directly beneath the image.
- `## Limitations` explicitly states equal 3-GPU cross-node TCP scope, the cold-cache re-run of `8k`
  `c=4`, single-pass variance, and that standalone *TPD*, *TS*, and *RDMA* runs are unmeasured.

**F3. Restore pure EPD docs and deduplicate sibling public pages.**
Update existing public pages under `docs/modules/model-deployment/` so each fact has one owner.
Acceptance:

- [encode-prefill-decode.md](../docs/modules/model-deployment/encode-prefill-decode.md): removes
  `## Tokenize role` and the *Tokenize* rows from `Role placement preferences`, restores pure
  three-role *EPD* scope, keeps a brief pointer to `disaggregated-tokenization.md` in the intro and
  `**See also**`, and points `**Next**` to `disaggregated-tokenization.md`.
- [encode-prefill-decode-benchmark.md](../docs/modules/model-deployment/encode-prefill-decode-benchmark.md):
  removes `## TEPD disaggregation comparison` and all *TEPD* text from the intro and `Limitations`,
  restores pure H100 *EPD* TCP + InfiniBand RDMA benchmark scope, and adds
  `disaggregated-tokenization-benchmark.md` to `**See also**`.
- [prefill-decode.md](../docs/modules/model-deployment/prefill-decode.md): updates
  `### Router token counting` to document the *Tokenize* (*TPD*) exception (a *Tokenize* role serves
  `/render` on CPU, so GPU roles need no `--enable-scale-out`) and links to
  `disaggregated-tokenization.md` in prose and `**See also**`.
- [configuration.md](../docs/modules/model-deployment/configuration.md): condenses
  `### Tokenize role` to a concise summary matching `### Prefill and decode` and links to
  `disaggregated-tokenization.md` for full configuration, admission, and operational details.
- [routing.md](../docs/modules/model-deployment/routing.md): keeps router-owned behavior in
  `## Tokenizer routing` and updates cross-links from `encode-prefill-decode.md#tokenize-role` to
  `disaggregated-tokenization.md`.
- [engine-versions.md](../docs/modules/model-deployment/engine-versions.md): verifies *Tokenize*
  rows and links point to `disaggregated-tokenization.md` and `routing.md`.
- [_index.md](../docs/modules/model-deployment/_index.md): adds a bullet under `## Configuration`
  for `Disaggregated Tokenization` and `Disaggregated Tokenization Benchmark` directly after
  `Encode, Prefill and Decode`.

**F4. Site navigation, documentation index, and page-map registration.**
Update all discovery and governance tables in the same change.
Acceptance:

- [site/data/navigation.yaml](../site/data/navigation.yaml): adds `disaggregated-tokenization` and
  `disaggregated-tokenization-benchmark` immediately after `encode-prefill-decode-benchmark` in
  `order`, maps `disaggregated-tokenization-benchmark` under `children`, and registers labels
  `Disaggregated Tokenization` and `Benchmark`.
- [docs/README.md](../docs/README.md): registers both pages in `## Module map` (`Model Deployment`)
  and `## All pages` (`Model Deployment`) in exact navigation order with H1 character-for-character
  parity, and indexes this spec in `Model Deployment` `Specs`.
- [page-map.md](../.agents/skills/gpustack-operator-docs/references/page-map.md): adds `Owns` and
  `Never` entries for both new pages and updates `encode-prefill-decode.md`,
  `encode-prefill-decode-benchmark.md`, and `prefill-decode.md`.

**F5. LLM Reference zone (`docs/reference/`) contract sync.**
Update the `ModelDeployment` reference contracts from current Go code (`pkg/worker/`) so `/llms.txt`
agents receive accurate `Tokenize` specifications.
Acceptance:

- [model-deployment-internals.md](../docs/reference/model-deployment-internals.md): records
  `role-kind: tokenize`, CPU-only non-Kueue metadata, reciprocal `Tokenize` ↔ Router weight-50 soft
  affinity, and `Tokenize` admission refusal catalog rows.
- [model-deployment-parameters.md](../docs/reference/model-deployment-parameters.md): records
  managed `vllm launch render` synthesized flags, `llm-d-router` `token-producer` (`vllm.url`),
  `forward-prompt-token-ids` (`trustCallerTokenIDs: false`), single-Pod DP TEPD
  `precise-prefix-cache-producer`, decode sidecar `--forward-prompt-token-ids`, `role-kind!=tokenize`
  / undivided `role-kind=server` selector rules, and metadata-only CSI (`delivery=metadata` +
  `client-config`).
- [model-deployment-status.md](../docs/reference/model-deployment-status.md): records `T` ordering
  in `status.roleSummary`, `RoleKindsReady`, single-Pod DP TEPD `KVEventsPublishing=True`,
  `GroupForward` `NotApplicable`, and `status.router.roles[]` exclusion.
- [model-deployment-shutdown.md](../docs/reference/model-deployment-shutdown.md): records the
  bounded withdrawal, drain, and settle retirement window for `Tokenize` without inference-gauge
  idle reads.
- [model-deployment-metrics.md](../docs/reference/model-deployment-metrics.md): records that
  healthy `Tokenize` `Pod`s without `vllm:*` inference gauges do not mark `/metrics` `partial: true`,
  while scrape failures still set `partial: true`.
- [model-deployment-scaling-internals.md](../docs/reference/model-deployment-scaling-internals.md):
  records `Tokenize` exclusion from catalog priors, planner, sampler, actuation, and webhook replica
  fence.
- [docs/reference/README.md](../docs/reference/README.md): adds `Tokenize` / `Disaggregated
  Tokenization` task routing and exact aliases pointing to the updated reference pages and
  `disaggregated-tokenization.md`.

**F6. Documentation lint and Hugo site build verification.**
Acceptance:

- `make lint docs` exits `0`.
- `bash .agents/skills/gpustack-operator-docs/scripts/check-docs.sh --report` reports zero shape
  warnings on all created and edited pages.
- `SITE_BASE_URL=https://docs.gpustack.ai/gpustack-operator/main/ make site` exits `0` and
  generated HTML verifies sidebar hierarchy (`Disaggregated Tokenization` → `Benchmark`),
  breadcrumbs, H1 titles, `/llms.txt` entries, and `/reference/*.md` exports.

### Notes / Constraints / Caveats

- **Three-zone documentation contract** ([conventions.md](../.agents/skills/gpustack-operator-docs/references/conventions.md)):
  Public pages (`docs/modules/**`) must never link to `docs/reference/**` or `docs/contribute/**`.
  Reference pages (`docs/reference/*.md`) stay flat with an opening `Evidence: contract.` label and
  no `**Next**` footer.
- **Heading and prose caps** ([check-docs.sh](../.agents/skills/gpustack-operator-docs/scripts/check-docs.sh)):
  Hard `H1`–`H3` ceiling across `docs/**`; public pages `<= 8` content `##` headings; every H2–H3
  `<= 4` words and `<= 32` visible chars (excluding numbered prefixes; hyphenated parts count as
  separate words); sentence case below H1; zero interrogatives, layout-container nouns, or leading
  articles; prose paragraphs `<= 5` lines and `<= 500` rendered characters.
- **Architectural distinction behind naming**: `Encode` is valid only inside the three-role
  `Encode` + `Prefill` + `Decode` triad, so `Encode, Prefill and Decode` keeps its name and URLs.
  `Tokenize` composes with `Server` (*TS*), `Prefill` + `Decode` (*TPD*), and `Encode` + `Prefill`
  + `Decode` (*TEPD*), so the new capability page is named `Disaggregated Tokenization`.
- **Benchmark evidence provenance**: All benchmark numbers come from the committed 4 × L40S capture
  originally merged in [encode-prefill-decode-benchmark.md](../docs/modules/model-deployment/encode-prefill-decode-benchmark.md)
  and [2026-12-24-model-deployment-tepd-disaggregation.md](../specs/2026-12-24-model-deployment-tepd-disaggregation.md).
  No new cluster measurements are invented or extrapolated.
- **Cloudflare TEPD distinction**: Cloudflare's TEPD post
  ([blog](https://blog.cloudflare.com/tepd-disaggregation/), December 23, 2026) skips vision encoding
  on warm KV prefixes using a custom Rust load balancer. GPUStack Operator uses upstream
  `vllm launch render` + `llm-d-router` `v1.1.0`, which still calls `Encode` on every multimodal
  request and skips `prompt_token_ids` injection when multimodal features are present. Public docs
  state GPUStack's observed behavior directly.

### Boundaries

- **Always:**
  - Preserve `encode-prefill-decode.md` and `encode-prefill-decode-benchmark.md` filenames and H1
    titles to protect published URLs.
  - Preserve every captured benchmark measurement at full precision with zero rounding or fabrication.
  - Verify every `docs/reference/` contract statement against Go code under `pkg/worker/`.
  - Keep `site/data/navigation.yaml`, `docs/README.md`, `docs/reference/README.md`, and `page-map.md`
    synchronized in the same change.
  - Run `make lint docs`, `check-docs.sh --report`, and `SITE_BASE_URL=... make site` before
    finishing.
- **Ask first:**
  - Changing any existing page filename, URL slug, or H1 outside the new disaggregated tokenization
    pages.
  - Modifying Go source, API schemas, or router manifests.
  - Provisioning GPU nodes to run new *TPD*/*TS* benchmarks or live walkthrough captures.
- **Never:**
  - Add links from public pages (`docs/modules/**`) to `docs/reference/**` or `docs/contribute/**`.
  - Fabricate `kubectl` walkthrough output or unmeasured *TPD*/*TS* benchmark numbers.
  - Use banned metaphors (`arm`, `leg`, `knob`, `wiring`) or dev-journal noise stamps in public docs.
  - Hand-edit generated Helm chart documentation (`deploy/gpustack-operator/chart/README.md`).

### Risks and Mitigations

- Broken inbound anchors across `docs/` or `.agents/skills/` after removing `## Tokenize role` from
  `encode-prefill-decode.md` and `## TEPD disaggregation comparison` from
  `encode-prefill-decode-benchmark.md` → Run a repository-wide grep for both anchors before removal
  and verify zero broken references with `make lint docs` (`check-docs.sh` + `check-crossrefs.sh`).
- Public pages accidentally leaking links to `docs/reference/` while deduplicating `Tokenize` rules
  → Keep operator tasks and rules inline on `disaggregated-tokenization.md` and enforce strict zone
  isolation via `make lint docs`.
- New SVG diagrams or benchmark charts failing contrast, dark mode, or layout legibility → Reuse
  the exact CSS custom-property light/dark palette and typography classes from
  [model-deployment-epd.svg](../docs/assets/diagrams/model-deployment-epd.svg) and
  [encode-prefill-decode-benchmark-tcp.svg](../docs/assets/diagrams/encode-prefill-decode-benchmark-tcp.svg),
  and verify rendered output in Hugo `make site`.
- `docs/reference/` contract statements drifting from the merged #1030 Go implementation → Cross-check
  every flag, label, condition, refusal reason, and retirement constant directly against
  `pkg/worker/` before writing.
- New pages exceeding `check-docs.sh` caps (`<= 8` public `##` sections, `<= 4` words / `<= 32`
  chars per H2–H3, `<= 5` lines per paragraph) → Run `check-docs.sh --report` iteratively while
  authoring each page.

## Design Details

### Commands

**Execution environment:**

- **Local host (macOS, `hugo v0.170.1`, `python3 3.11`, `bash`):** All documentation linting,
  SVG XML validation, reference link rewriting, and Hugo site builds run locally. No Go toolchain
  or remote Kubernetes cluster is required.

```bash
make lint docs                                                             # runs check-docs, check-specs, check-crossrefs, hack/check/skills.sh, and make site
bash .agents/skills/gpustack-operator-docs/scripts/check-docs.sh --report  # per-page shape metrics and warnings (H2/H3, paragraphs, caps)
SITE_BASE_URL=https://docs.gpustack.ai/gpustack-operator/main/ make site   # production-baseURL Hugo build + site-links.py + agent-index.py
```

### Project Structure

Proposed new files (created during build):

- `docs/modules/model-deployment/disaggregated-tokenization.md`: standalone capability guide for
  CPU-only `Tokenize` across *TS*, *TPD*, and *TEPD*.
- `docs/modules/model-deployment/disaggregated-tokenization-benchmark.md`: standalone child
  benchmark page for the 4 × L40S equal 3-GPU *EPD* vs *TEPD* comparison.
- `docs/assets/diagrams/model-deployment-disaggregated-tokenization.svg`: light/dark WCAG-AA
  architecture flowchart showing `Tokenize` beside `llm-d-router` across text and multimodal paths.
- `docs/assets/diagrams/disaggregated-tokenization-benchmark-multimodal.svg` and
  `docs/assets/diagrams/disaggregated-tokenization-benchmark-text.svg`: light/dark WCAG-AA SVG
  charts for Suite 1 (multimodal context scaling) and Suite 4 (long-context text).

Existing files to update:

- [docs/modules/model-deployment/encode-prefill-decode.md](../docs/modules/model-deployment/encode-prefill-decode.md)
  and [docs/modules/model-deployment/encode-prefill-decode-benchmark.md](../docs/modules/model-deployment/encode-prefill-decode-benchmark.md):
  restore pure *EPD* guide and H100 *EPD* benchmark with cross-links to the new pages.
- [docs/modules/model-deployment/prefill-decode.md](../docs/modules/model-deployment/prefill-decode.md),
  [docs/modules/model-deployment/configuration.md](../docs/modules/model-deployment/configuration.md),
  [docs/modules/model-deployment/routing.md](../docs/modules/model-deployment/routing.md),
  [docs/modules/model-deployment/engine-versions.md](../docs/modules/model-deployment/engine-versions.md),
  and [docs/modules/model-deployment/_index.md](../docs/modules/model-deployment/_index.md):
  deduplicate `Tokenize` rules, document the *TPD* `--enable-scale-out` exemption, and align links.
- [site/data/navigation.yaml](../site/data/navigation.yaml),
  [docs/README.md](../docs/README.md), and
  [.agents/skills/gpustack-operator-docs/references/page-map.md](../.agents/skills/gpustack-operator-docs/references/page-map.md):
  navigation hierarchy, index tables, and ownership boundaries.
- [docs/reference/model-deployment-internals.md](../docs/reference/model-deployment-internals.md),
  [docs/reference/model-deployment-parameters.md](../docs/reference/model-deployment-parameters.md),
  [docs/reference/model-deployment-status.md](../docs/reference/model-deployment-status.md),
  [docs/reference/model-deployment-shutdown.md](../docs/reference/model-deployment-shutdown.md),
  [docs/reference/model-deployment-metrics.md](../docs/reference/model-deployment-metrics.md),
  [docs/reference/model-deployment-scaling-internals.md](../docs/reference/model-deployment-scaling-internals.md),
  and [docs/reference/README.md](../docs/reference/README.md): `Tokenize` LLM reference contracts.

### Code Style

Match the sibling topology registration pattern in [site/data/navigation.yaml](../site/data/navigation.yaml):

```yaml
order:
  /docs/modules/model-deployment/:
    - prefill-decode
    - prefill-decode-benchmark
    - encode-prefill-decode
    - encode-prefill-decode-benchmark
    - disaggregated-tokenization
    - disaggregated-tokenization-benchmark
children:
  /docs/modules/model-deployment/encode-prefill-decode/:
    - encode-prefill-decode-benchmark
  /docs/modules/model-deployment/disaggregated-tokenization/:
    - disaggregated-tokenization-benchmark
labels:
  /docs/modules/model-deployment/disaggregated-tokenization/: Disaggregated Tokenization
  /docs/modules/model-deployment/disaggregated-tokenization-benchmark/: Benchmark
```

Key conventions:

- Follow [conventions.md](../.agents/skills/gpustack-operator-docs/references/conventions.md):
  80% ASD-STE100 English, `H1`–`H3` ceiling, `<= 8` public `##` headings, H2–H3 `<= 4` words and
  `<= 32` visible chars, Pretty YAML with full resource headers, kind plurals (`` `Pod`s ``),
  standard glossary terms, and relative links obeying three-zone isolation.
- Pair every SVG flowchart with a hidden Mermaid comment using `->` and `..>` arrows.
- Keep `docs/README.md` labels equal to each page's H1 character for character in navigation order.

### Implementation Plan

**Phase 1. Parallel authoring of new public pages, SVGs, and LLM Reference contracts.**

- [x] **T1 · Author `Disaggregated Tokenization` guide and architecture SVG**
      Blocked by: None
      Owns: `docs/modules/model-deployment/disaggregated-tokenization.md`, `docs/assets/diagrams/model-deployment-disaggregated-tokenization.svg`
      Acceptance: Creates `disaggregated-tokenization.md` (`H1: Disaggregated Tokenization`) matching the serving-topology archetype (`<= 8` content `##` headings, `H1`–`H3` ceiling, H2–H3 `<= 4` words / `<= 32` chars, `## Contents`, `**See also**`, `**Next**` → `disaggregated-tokenization-benchmark.md`). Covers *TS*, *TPD*, and *TEPD* with Pretty YAML manifests for *TPD* and *TEPD* plus *TS* role-shape guidance, CPU-only sizing, optional `roles[].image` + `roles[].engineVersion`, `SGLang` take-over (`roles[].command`), metadata-only `model.artifactRef` CSI delivery, `llm-d-router` request flow (`token-producer`, `forward-prompt-token-ids`, `--forward-prompt-token-ids`, single-Pod DP `precise-prefix-cache-producer`, `--enable-scale-out` removal), reciprocal `Tokenize` ↔ Router weight-50 affinity, `status.roleSummary` `T`-first ordering, `RoleKindsReady`, bounded retirement, manual scaling / scaler exclusion, downgrade deletion prerequisite, upstream limits (no skip-encode on warm KV prefix, multimodal `prompt_token_ids` skip, `@` refusal on single-Pod DP *TEPD*, non-`llm-d-router` idle behavior, flag parity), and a `## Results` pointer. Creates light/dark WCAG-AA `model-deployment-disaggregated-tokenization.svg` with `<title>`, `<desc>`, and paired hidden Mermaid comment (`->` / `..>`). Zero links into `docs/reference/` or `docs/contribute/`; zero banned metaphors (`arm`, `leg`, `knob`, `wiring`).
      Verify: `python3 -c "import xml.etree.ElementTree as ET; ET.parse('docs/assets/diagrams/model-deployment-disaggregated-tokenization.svg')" && bash .agents/skills/gpustack-operator-docs/scripts/check-docs.sh --report` (zero shape warnings on `disaggregated-tokenization.md`; cross-page link to T2 resolves at T5)

- [x] **T2 · Author `Disaggregated Tokenization Benchmark` page and SVG charts**
      Blocked by: None
      Owns: `docs/modules/model-deployment/disaggregated-tokenization-benchmark.md`, `docs/assets/diagrams/disaggregated-tokenization-benchmark-multimodal.svg`, `docs/assets/diagrams/disaggregated-tokenization-benchmark-text.svg`
      Acceptance: Creates `disaggregated-tokenization-benchmark.md` (`H1: Disaggregated Tokenization Benchmark`) matching the sibling benchmark archetype (`Summary` with `**Choose *TEPD***` / `**Choose *EPD***`, `### Benefits`, `### Trade-offs` → `Environment` → `Results` Suites 1–4 → `Verification` → `Limitations`; `**Next**` → `elastic-ep.md`). Preserves all 19 captured 4 × L40S equal 3-GPU *EPD* (`1R1E1P1D`) vs *TEPD* (`1R2T1E1P1D`) cells (308/308 requests per configuration, zero errors) at exact precision with bold comparison highlights and `configuration` terminology (never `arm`). Creates light/dark WCAG-AA `disaggregated-tokenization-benchmark-multimodal.svg` (Suite 1 *TTFT* p50 and output throughput across `1k`–`8k`, `c=1,4,8`) and `disaggregated-tokenization-benchmark-text.svg` (Suite 4 *TTFT* p50 and output throughput across `4k`/`8k` text, `c=4,8`) matching `encode-prefill-decode-benchmark-tcp.svg` tokens and classes, with `<title>`, `<desc>`, axis units, legends, and one-sentence delta takeaways. Records equal 3-GPU cross-node TCP scope, cold-cache `8k` `c=4` re-run, single-pass variance, and unmeasured standalone *TPD*, *TS*, and *RDMA* runs in `Limitations`.
      Verify: `python3 -c "import xml.etree.ElementTree as ET; [ET.parse(p) for p in ('docs/assets/diagrams/disaggregated-tokenization-benchmark-multimodal.svg','docs/assets/diagrams/disaggregated-tokenization-benchmark-text.svg')]" && bash .agents/skills/gpustack-operator-docs/scripts/check-docs.sh --report` (zero shape warnings on `disaggregated-tokenization-benchmark.md`; cross-page link to T1 resolves at T5)

- [x] **T3 · Sync shipped `Tokenize` Go contracts into `docs/reference/model-deployment-*.md`**
      Blocked by: None
      Owns: `docs/reference/model-deployment-internals.md`, `docs/reference/model-deployment-parameters.md`, `docs/reference/model-deployment-status.md`, `docs/reference/model-deployment-shutdown.md`, `docs/reference/model-deployment-metrics.md`, `docs/reference/model-deployment-scaling-internals.md`
      Acceptance: Cross-checks shipped #1030 Go implementation under `pkg/worker/` and updates all six reference contract pages: `model-deployment-internals.md` (`role-kind: tokenize`, CPU-only non-Kueue metadata, reciprocal `Tokenize` ↔ Router weight-50 affinity, `Tokenize` refusal catalog rows), `model-deployment-parameters.md` (`vllm launch render` argv, `llm-d-router` `token-producer` `vllm.url`, `forward-prompt-token-ids` with `trustCallerTokenIDs: false`, single-Pod DP TEPD `precise-prefix-cache-producer`, decode sidecar `--forward-prompt-token-ids`, `role-kind!=tokenize` and undivided `role-kind=server` selector hygiene, metadata-only CSI `delivery=metadata` + `client-config`), `model-deployment-status.md` (`T`-first `roleSummary`, `RoleKindsReady`, single-Pod DP TEPD `KVEventsPublishing=True`, `GroupForward` `NotApplicable`, `status.router.roles[]` exclusion), `model-deployment-shutdown.md` (bounded withdrawal + drain + settle retirement window without inference-gauge idle reads), `model-deployment-metrics.md` (healthy `Tokenize` `Pod`s without `vllm:*` gauges exempt from `partial: true`, scrape failures still set `partial: true`), and `model-deployment-scaling-internals.md` (`Tokenize` exclusion from catalog priors, planner, sampler, actuation, and webhook replica-edit fence). Preserves `Evidence: contract.`, `H1`–`H3` ceiling, and `**See also**`-only footers.
      Verify: `bash .agents/skills/gpustack-operator-docs/scripts/check-docs.sh --report` (zero errors or shape warnings across `docs/reference/model-deployment-*.md`)

**Phase 2. Restore pure EPD docs and deduplicate sibling public pages.**

- [x] **T4 · Restore pure EPD pages and deduplicate sibling `model-deployment` guides**
      Blocked by: T1, T2
      Owns: `docs/modules/model-deployment/encode-prefill-decode.md`, `docs/modules/model-deployment/encode-prefill-decode-benchmark.md`, `docs/modules/model-deployment/prefill-decode.md`, `docs/modules/model-deployment/configuration.md`, `docs/modules/model-deployment/routing.md`, `docs/modules/model-deployment/engine-versions.md`
      Acceptance: Removes `## Tokenize role` and *Tokenize* placement rows from `encode-prefill-decode.md` (keeping one concise pointer to `disaggregated-tokenization.md` and `**Next**` → `disaggregated-tokenization.md`). Removes `## TEPD disaggregation comparison` and *TEPD* mentions from `encode-prefill-decode-benchmark.md` (restoring pure H100 *EPD* TCP + RDMA benchmark and adding `disaggregated-tokenization-benchmark.md` to `**See also**`). Updates `prefill-decode.md` (`### Router token counting` and `**See also**`) with the *TPD* / *Tokenize* `--enable-scale-out` exemption and link to `disaggregated-tokenization.md`. Condenses `configuration.md` `### Tokenize role` to a short summary + link matching `### Prefill and decode`. Repoints `routing.md` and `engine-versions.md` *Tokenize* links from `encode-prefill-decode.md#tokenize-role` to `disaggregated-tokenization.md`. Preserves `encode-prefill-decode.md` and `encode-prefill-decode-benchmark.md` filenames and H1 titles.
      Verify: `bash .agents/skills/gpustack-operator-docs/scripts/check-docs.sh --report` (zero broken links to `#tokenize-role` or `#tepd-disaggregation-comparison`, zero shape warnings across all six updated pages)

**Phase 3. Navigation, index, hub registration, and full site verification.**

- [ ] **T5 · Register pages across site navigation, indexes, page-map, and verify full site build**
      Blocked by: T3, T4
      Owns: `site/data/navigation.yaml`, `docs/README.md`, `docs/modules/model-deployment/_index.md`, `docs/reference/README.md`, `.agents/skills/gpustack-operator-docs/references/page-map.md`
      Acceptance: Registers `disaggregated-tokenization` (`Disaggregated Tokenization`) and child `disaggregated-tokenization-benchmark` (`Benchmark`) immediately after `encode-prefill-decode-benchmark` in `site/data/navigation.yaml` (`order`, `children`, `labels`). Adds both pages in exact navigation order with exact H1 parity to `docs/README.md` (`## Module map` and `## All pages`) and indexes this spec in `Model Deployment` `Specs`. Adds `Disaggregated Tokenization` and `Disaggregated Tokenization Benchmark` to `docs/modules/model-deployment/_index.md`. Updates `docs/reference/README.md` task routing and exact aliases pointing to `disaggregated-tokenization.md` and updated reference sections. Updates `page-map.md` with `Owns` / `Never` entries for both new pages and updated boundaries for `encode-prefill-decode.md`, `encode-prefill-decode-benchmark.md`, and `prefill-decode.md`. Full automated gates and production-baseURL Hugo build pass with verified sidebar hierarchy, breadcrumbs, H1 alignment, `/llms.txt`, and `/reference/*.md` exports.
      Verify: `make lint docs && bash .agents/skills/gpustack-operator-docs/scripts/check-docs.sh --report && SITE_BASE_URL=https://docs.gpustack.ai/gpustack-operator/main/ make site`

### Test Plan

[ ] I/we understand the owners of the involved components may require updates to existing tests to make this
code solid enough prior to committing the changes necessary to implement this enhancement.

#### Prerequisite testing updates

- Confirm baseline `bash .agents/skills/gpustack-operator-docs/scripts/check-docs.sh --report` passes on the current tree before edits (verified: 92 docs pages checked, 0 errors).
- Confirm all inbound references to removed anchors (`encode-prefill-decode.md#tokenize-role` and `encode-prefill-decode-benchmark.md#tepd-disaggregation-comparison`) are inventoried across `docs/`, `site/data/`, `site/content/`, `.agents/`, and `README.md` (verified: 6 references across 3 files).

#### Unit tests

None — no Go, Python, or shell source code is modified. All repository documentation script self-tests run automatically inside `make lint docs` (`check-docs.sh`, `check-specs.sh`, `check-crossrefs.sh`, `hack/check/skills.sh`).

#### Integration tests

- **Documentation contract gate (`make lint docs`)**: verifies Markdown links and `#anchors`, strict three-zone link isolation (zero public links to `docs/reference/` or `docs/contribute/`), `H1`–`H3` heading ceiling, `<= 8` public `##` sections, heading word/character caps (`<= 4` words, `<= 32` chars), kind-plural rules, prose paragraph caps (`<= 5` lines / `500` chars), `docs/README.md` H1 parity and navigation order, `docs/reference/README.md` hub coverage, spec status and index registration (`check-specs.sh`), cross-reference parity (`check-crossrefs.sh`), and skill checks (`hack/check/skills.sh`).
- **Per-page shape audit (`check-docs.sh --report`)**: verifies zero warnings across all created and edited public and reference pages.
- **Hugo static site build and link/export verification (`SITE_BASE_URL=https://docs.gpustack.ai/gpustack-operator/main/ make site`)**: executes `hack/site/rewrite_reference.py`, Hugo HTML/Markdown generation, `hack/check/site-links.py` (rendered HTML links and heading IDs), and `hack/check/agent-index.py` (`/llms.txt`, `/docs/*/index.md`, and `/reference/*.md` exports).
- **SVG XML and accessibility check**: verifies all three new SVGs under `docs/assets/diagrams/` parse cleanly via Python `xml.etree.ElementTree`, declare `<title>` and `<desc>`, use the repository light/dark CSS tokens, and pair flow diagrams with hidden Mermaid comments.

#### e2e tests

Not applicable — this change modifies documentation, SVG diagrams, and Hugo navigation only, with zero changes to operator controllers, webhooks, CRDs, or container images. Post-build inspection of rendered HTML under `site/public/docs/modules/model-deployment/` confirms sidebar nesting (`Disaggregated Tokenization` → `Benchmark`), breadcrumbs, H1 alignment, and light/dark SVG rendering.

## Alternatives

- **Name the new pages `Tokenize, Encode, Prefill and Decode` (`tokenize-encode-prefill-decode.md`).**
  Rejected: `Tokenize` supports *TS*, *TPD*, and *TEPD* equally. A *TEPD*-only title repeats the
  coupling defect and creates a 36-character sidebar label.
- **Name the new pages `Tokenize` (`tokenize.md`).**
  Rejected: sibling sidebar labels name serving topologies and capabilities (`Prefill and Decode`,
  `Encode, Prefill and Decode`, `Elastic EP`, `External DP`), not single enum role names.
- **Rename `Encode, Prefill and Decode` to `Disaggregated Encode`.**
  Rejected: `Encode` is admitted only in the fixed `Encode` + `Prefill` + `Decode` triad (never
  beside `Server`), so `Disaggregated Encode` would misstate its contract while breaking published
  URLs and touching 68 references across 21 files.
- **Block the documentation split until a live GPU *PD* vs *TPD* benchmark runs.**
  Rejected: running a new GPU cluster benchmark delays fixing the broken site layout. Splitting the
  verified 4 × L40S *EPD* vs *TEPD* capture now fixes structure immediately while leaving room to
  append *TPD* or *RDMA* follow-up sections later.
- **Skip `docs/reference/` updates and restructure only the public site.**
  Rejected: leaving `docs/reference/model-deployment-*.md` without `Tokenize` contracts causes
  `/llms.txt` agent documentation to disagree with the shipped #1030 code and public guides.

## Open Questions

1. **Follow-up *TPD* / *TS* and *RDMA* benchmarks:** Should a future benchmark run capture equal-GPU
   *PD* vs *TPD* (long-context text) and *RDMA* *TEPD* comparisons to append to
   `disaggregated-tokenization-benchmark.md`?
2. **Follow-up live walkthrough:** Should a future cluster run capture verbatim `kubectl` output
   for a `docs/walkthroughs/model-deployment/disaggregated-tokenization.md` walkthrough covering
   *TPD* and *TEPD*?
