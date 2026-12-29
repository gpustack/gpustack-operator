# Disaggregated Tokenization

A *Tokenize* role runs a GPU-less render server on CPU `Pod`s to offload prompt tokenization from
accelerator-backed roles. See [Model Deployment Configuration](/gpustack-operator/v0.14.0-rc2/docs/modules/model-deployment/configuration/index.md) for base role
fields.

It composes with any serving shape behind a managed router: *tokenize/server (TS)* beside a
*Server* role, *tokenize/prefill/decode (TPD)* beside a *prefill/decode (PD)* pair, and
*tokenize/encode/prefill/decode (TEPD)* beside an *encode/prefill/decode (EPD)* triad.

![Disaggregated tokenization flow across text and multimodal paths](/gpustack-operator/v0.14.0-rc2/docs/assets/diagrams/model-deployment-disaggregated-tokenization.svg)

<!--
flowchart LR
    CLIENT["Client requests"] -> ROUTER["llm-d-router (EPP)"]
    ROUTER -> TOKENIZE["Tokenize Role Pods (CPU): vllm launch render /v1/*/render"]
    TOKENIZE -> ROUTER
    ROUTER -> PREFILL["Prefill / Server Role Pod: Path A prompt_token_ids"]
    ROUTER -> ENCODE["Encode Role Pod (TEPD): Path B multimodal"]
    ENCODE -> PREFILL
    PREFILL -> DECODE["Decode Role Pod: KV state and routing sidecar"]
    DECODE -> CLIENT
    PREFILL ..> ROUTER
-->

## Contents

- [Configuration](#configuration)
- [Request flow](#request-flow)
- [Admission constraints](#admission-constraints)
- [Operations](#operations)
- [Limitations](#limitations)
- [Results](#results)

## Configuration

Declare one `kind: Tokenize` role beside a serving shape and *`spec.router`*. Set at least two
replicas and explicit CPU and memory requests for production availability.

### TPD deployment

Pair *Tokenize* with *Prefill* and *Decode* to offload tokenization on text-only *PD* workloads:

```yaml
apiVersion: worker.gpustack.ai/v1
kind: ModelDeployment
metadata:
  name: qwen-tpd
  namespace: team-a
spec:
  model:
    name: Qwen/Qwen3-32B
  engine:
    name: vLLM  # enum: vLLM, SGLang
    image: gpustack/runner:cuda13.0-vllm0.34.0  # GPU runner also runs vllm launch render CPU-only
  router:
    name: llm-d-router  # required: token-producer calls the Tokenize Service
  roles:
    - name: tokenize
      kind: Tokenize  # CPU-only render server; at most one per deployment
      replicas: 2  # scale horizontally on CPU for availability
      resources:
        cpu: "4"
        ram: 8Gi
    - name: prefill
      kind: Prefill
      replicas: 1
      acceleratorType: gpustack--nvidia-h100-80gb-hbm3-linux-amd64
      resources:
        accelerator: "1"  # no --enable-scale-out needed when Tokenize is declared
    - name: decode
      kind: Decode
      replicas: 1
      acceleratorType: gpustack--nvidia-h100-80gb-hbm3-linux-amd64
      resources:
        accelerator: "1"
```

### TEPD deployment

Add *Tokenize* beside *Encode*, *Prefill* and *Decode* for multimodal workloads:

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
    name: vLLM  # enum: vLLM, SGLang
    image: gpustack/runner:cuda13.0-vllm0.34.0  # must meet the EPD matrix version floor
  router:
    name: llm-d-router  # required: token-producer calls the Tokenize Service
  roles:
    - name: tokenize
      kind: Tokenize  # CPU-only render server; at most one per deployment
      replicas: 2  # scales on CPU, independent of the GPU roles
      # Optional CPU image override. Non-runner images require an explicit engineVersion
      # on the serving roles' (major, minor, patch) release line.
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
        accelerator: "1"  # defaults to 1 on an accelerated AcceleratorType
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

GPU roles keep every connector and platform rule from
[Encode, Prefill and Decode](/gpustack-operator/v0.14.0-rc2/docs/modules/model-deployment/encode-prefill-decode/index.md) and
[Prefill and Decode](/gpustack-operator/v0.14.0-rc2/docs/modules/model-deployment/prefill-decode/index.md).

### TS deployment

To build a *TS* deployment, replace the *Prefill* and *Decode* roles in the *TPD* manifest with
one or more `kind: Server` roles beside the same *Tokenize* role and *`spec.router`*.

*Server* `Pod`s receive forwarded `prompt_token_ids` on text prompts and need no
`--enable-scale-out` behind `llm-d-router`.

### CPU image and sizing

Standard CUDA `gpustack/runner` images run `vllm launch render` GPU-less on CPU `Node`s. Set
*`roles[].image`* and *`roles[].engineVersion`* on the same `(major, minor, patch)` release line to
run a dedicated CPU image instead.

- **Availability**: Set *`replicas`* to `2` or higher so one `Pod` restart does not stall render
  calls.
- **CPU and RAM**: Set explicit `cpu` and `ram` requests; the operator applies no unit preset to
  CPU-only roles.
- **Take-over command**: `SGLang` has no managed render server, so its *Tokenize* role must set
  *`roles[].command`*. A take-over *`roles[].command`* is also allowed on `vLLM`, including in
  *TEPD*.

### Model artifact delivery

When *`spec.model.artifactRef`* is set, delivery to *Tokenize* `Pod`s depends on the artifact
delivery mode:

| Delivery mode | Behavior on *Tokenize* |
|---|---|
| `Engine` | Passes repository and `--revision` with the download cache volume; loads only config and tokenizer files |
| `PVC`, `Image` | Mounts the model read-only at `/var/lib/gpustack/model` as declared |
| `Node`, `Remote` (`Require` or `Prefer`) | Mounts a read-only metadata-only CSI view (`delivery=metadata`) plus the discovery `ConfigMap` |

With `Node` or `Remote` delivery, CPU `Node`s fetch only config and tokenizer files from in-cluster
`model-transfer` sources without pulling model weights. `Require` never blocks a deployment on the
*Tokenize* role.

## Request flow

On `vLLM`, a managed *Tokenize* role runs `vllm launch render <model>` with `/health` probes. It
loads tokenizer and config files without model weights and renders no KV-transfer, KV-events,
encoder-cache or engine-sentinel configuration.

Under `llm-d-router` and `vLLM`, request processing follows four steps:

1. The router's `token-producer` (`vllm.url`) calls `/v1/*/render` on the *Tokenize* `Service`
   (`<deployment>-<role>`) and reads `token_ids` plus multimodal features (`mm_hashes` and
   `mm_placeholders`).
2. Because *Tokenize* serves `/render` unconditionally, GPU roles no longer need
   `--enable-scale-out`.
3. On single-`Pod` *data parallelism (DP)* *TS*, *TPD* and *TEPD*, *Server* or *Prefill*
   publishes KV events (`KVEventsPublishing=True` (`Publishing`)), and the router scores replicas
   with `precise-prefix-cache-producer`. Multi-`Pod` *DP* keeps `approx-prefix-cache-producer`.
4. Text-only prompts forward `prompt_token_ids` through `forward-prompt-token-ids`
   (`trustCallerTokenIDs: false`) and `--forward-prompt-token-ids` on the decode sidecar, so GPU
   workers skip re-tokenization. Multimodal prompts skip token-ID injection and traverse
   *Encode* → *Prefill* → *Decode*.

See [Tokenizer routing](/gpustack-operator/v0.14.0-rc2/docs/modules/model-deployment/routing/index.md#tokenizer-routing) for selector hygiene and router image floors,
and [Engine Compatibility](/gpustack-operator/v0.14.0-rc2/docs/modules/model-deployment/engine-versions/index.md) for engine version floors.

## Admission constraints

Admission enforces these rules on create and update:

- **Role count and shape**: Declare at most one *Tokenize* role per `ModelDeployment`, always with
  *`spec.router`*. It cannot stand alone; pair it with *Server*, *Prefill* + *Decode*, or *Encode*
  + *Prefill* + *Decode*.
- **CPU-only single `Pod`**: Refuses *`acceleratorType`*, positive *`resources.accelerator`*,
  *`resources.interface`*, and *`size`* other than `1`.
- **Disallowed modes**: Refuses *`pause: true`*, *`roles[].runtimeControl`*, and *external data
  parallelism (External DP)* or *hybrid load balancing (Hybrid LB)* on a managed *Tokenize* role,
  plus *elastic expert parallelism (Elastic EP)* on or beside *Tokenize*.
- **Engine command**: Managed `SGLang` *Tokenize* fails without *`roles[].command`*. Take-over
  *`roles[].command`* is allowed on *Tokenize* even inside *TEPD*.
- **Version parity**: Managed *Tokenize* must share every managed serving and encoding role's
  `(major, minor, patch)` *`engineVersion`* release line.
- **KV event topic delimiter**: `@` in *`spec.model.name`* is refused on single-`Pod` *DP* *TS*,
  *TPD* and *TEPD* behind `llm-d-router` because KV event topics (`kv@pod@<model>`) split on `@`.
- **HTTP port and TLS**: Managed routers require plaintext HTTP on *Tokenize*. *Tokenize* may
  declare its own TCP port and is exempt from shared serving-port equality.

## Operations

### Placement and services

*Tokenize* `Pod`s schedule through kube-scheduler with no Kueue `Pod` group. Accelerated sibling
roles retain atomic Kueue joint admission.

The operator adds reciprocal soft hostname affinity (`kubernetes.io/hostname`, weight `50`) between
*Tokenize* and the deployment's router `Pod`s. This shortens `/v1/*/render` round trips and keeps
CPU tokenization off GPU *Prefill* `Node`s.

Each *Tokenize* role publishes a `ClusterIP` `Service` named `<deployment>-<role>`. *Tokenize*
`Pod`s stay excluded from the front `<deployment>` `Service` and *`status.endpoint`*; send client
traffic to *`status.endpoint`*.

### Status and scaling

*`status.roleSummary`* orders `T` first (`1R2T1E1P1D`, `1R2T1P1D`, `1R2T1S`). `RoleKindsReady`
counts *Tokenize*, so zero ready *Tokenize* replicas set `RoleKindsReady=False`.

*Tokenize* exports no in-flight inference gauges, so scale-down uses the same bounded retirement
window as *Encode*: `30 s` withdrawal, `240 s` drain (`Draining`), `Pod` deletion, and `30 s`
settle (`Settling`).

`ModelDeploymentScaler` and `ModelDeploymentForger` exclude *Tokenize*. A scaler binding cannot
name the role in its roles or ratios, and the replica-edit fence skips it; scale *Tokenize*
replicas manually through *`roles[].replicas`*.

### Upgrades and downgrades

Role kinds are frozen after creation. Create a new `ModelDeployment` to adopt disaggregated
tokenization.

Before downgrading the operator to a release that predates `kind: Tokenize`, delete every
`ModelDeployment` declaring a *Tokenize* role. An older operator cannot map the unknown role kind.

## Limitations

- **Idle under other routers**: `vllm-router`, `sgl-router`, `sglang-gateway`, and `SGLang` behind
  `llm-d-router` admit *Tokenize* but keep *Tokenize* `Pod`s idle today. Unhealthy *Tokenize*
  `Pod`s still affect `RoleKindsReady`.
- **Warm multimodal prefixes**: `llm-d-router` still invokes *Encode* on every multimodal request,
  even when a warm KV prefix already covers the image.
- **Multimodal token forwarding**: Multimodal prompts skip `prompt_token_ids` injection because
  upstream vLLM requires processed multimodal features beside forwarded IDs.
- **Tokenizer flag parity**: Keep `--chat-template`, `--tokenizer`, `--tokenizer-mode`,
  `--enable-lora`, `--enable-auto-tool-choice` and `--reasoning-parser` aligned across roles,
  because serving roles execute forwarded token IDs directly.

## Results

A 4 × NVIDIA L40S equal 3-GPU comparison evaluated *EPD* (`1R1E1P1D`) against *TEPD* (`1R2T1E1P1D`)
over cross-node TCP across four suites (19 cells, 308 measured requests per configuration, zero
errors). Offloading `/v1/*/render` added +1.5% to +7.1% *time to first token (TTFT)* p50 overhead
at concurrency 1, while cutting *TTFT* and raising throughput at higher multimodal concurrency and
on `8k` text prompts. See [Disaggregated Tokenization Benchmark](/gpustack-operator/v0.14.0-rc2/docs/modules/model-deployment/disaggregated-tokenization-benchmark/index.md).

---

**See also** — [Model Deployment Configuration](/gpustack-operator/v0.14.0-rc2/docs/modules/model-deployment/configuration/index.md) (base role fields and admission rules) ·
[Prefill and Decode](/gpustack-operator/v0.14.0-rc2/docs/modules/model-deployment/prefill-decode/index.md) (pairing *prefill* and *decode* roles) ·
[Encode, Prefill and Decode](/gpustack-operator/v0.14.0-rc2/docs/modules/model-deployment/encode-prefill-decode/index.md) (multimodal *EPD* disaggregation and encoder-cache connectors) ·
[Disaggregated Tokenization Benchmark](/gpustack-operator/v0.14.0-rc2/docs/modules/model-deployment/disaggregated-tokenization-benchmark/index.md) (equal 3-GPU *EPD* versus *TEPD* measurements) ·
[Model Deployment Routing](/gpustack-operator/v0.14.0-rc2/docs/modules/model-deployment/routing/index.md) (tokenizer routing, selectors and router image floors) ·
[Engine Compatibility](/gpustack-operator/v0.14.0-rc2/docs/modules/model-deployment/engine-versions/index.md) (engine and router version floors)

**Next** → [Disaggregated Tokenization Benchmark](/gpustack-operator/v0.14.0-rc2/docs/modules/model-deployment/disaggregated-tokenization-benchmark/index.md) — compare equal-GPU *EPD* and *TEPD* latency and throughput.
