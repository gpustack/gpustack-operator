# Encode, Prefill and Decode

An *encode/prefill/decode (EPD)* deployment separates visual encoding from language generation across
three roles: multimodal requests traverse *Encode* → *Prefill* → *Decode* (*Encode* allocates no KV
cache and loads no language weights), while text-only requests skip *Encode*. See
[Model Deployment Configuration](/gpustack-operator/main/docs/modules/model-deployment/configuration/index.md) for base role fields and admission rules.

Adding the CPU-only *Tokenize* role extends the shape to *tokenize/encode/prefill/decode (TEPD)*
([Tokenize role](#tokenize-role)).

![Multimodal and text-only request flows](/gpustack-operator/main/docs/assets/diagrams/model-deployment-epd.svg)

<!--
flowchart LR
    CLIENT["Client requests"] -> ROUTER["llm-d-router and decode sidecar"]
    ROUTER -> ENCODE["Encode: multimodal only"] -> CACHE["Encoder cache connector"] -> PREFILL["Prefill"]
    ROUTER -> PREFILL
    PREFILL -> DECODE["Decode: KV state"] -> CLIENT
-->

## Contents

- [Configuration](#configuration)
- [Tokenize role](#tokenize-role)
- [Supported serving configurations](#supported-serving-configurations)
- [Encoder-cache connectors](#encoder-cache-connectors)
- [Operations](#operations)
- [Results](#results)

## Configuration

```yaml
apiVersion: worker.gpustack.ai/v1
kind: ModelDeployment
metadata:
  name: qwen-vl-epd
  namespace: team-a
spec:
  model:
    name: Qwen/Qwen2.5-VL-7B-Instruct
  engine:
    name: vLLM  # enum: vLLM, SGLang
    image: gpustack/runner:cuda13.0-vllm0.30.0  # must meet the admitted matrix version floor
  router:
    name: llm-d-router  # required to pair Encode, Prefill and Decode
  roles:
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

The operator injects the encoder-cache and KV-transfer connectors and attaches the decode routing
sidecar where needed. On vLLM *Encode*, the operator defaults `--mm-encoder-only`,
`--enforce-eager` and `--no-enable-prefix-caching`; *Prefill* and *Decode* keep CUDA graphs
enabled. See [EPD Walkthrough](/gpustack-operator/main/docs/walkthroughs/model-deployment/encode-prefill-decode/index.md) for
deployment steps and multimodal checks.

If *`spec.kvCache`* is set, the operator attaches only KV-bearing roles (*Prefill*, and *Decode* on
SGLang) to share language-model KV blocks. *Encode* receives no store configuration, multimodal
encoder embeddings are not cached in the pool, and combining *EPD* with *`spec.kvCache`* remains
unverified on hardware.

### Admission constraints

Admission enforces every rule below except the image version floor:

- **Role triad**: An *Encode* role requires one *Prefill* role, one *Decode* role, at most one role
  per kind, and no *Server* role.
- **Router required**: Set *`spec.router`*; omitting it fails admission.
- **Managed roles only**: *`roles[].command`* is refused on all three roles.
- **Uniform platform**: All three roles must resolve to the same accelerator manufacturer from
  their `AcceleratorType`; mixed or unknown platforms are refused.
- **Single-`Pod` encoder**: *Encode* requires `size: 1` and refuses *elastic expert parallelism
  (Elastic EP)* and *external data parallelism (External DP)*.
- **Image version floor**: Pick an image meeting the matching row in
  [Supported serving configurations](#supported-serving-configurations); admission does not read image tags.

## Tokenize role

A *Tokenize* role runs the engine's GPU-less render server on CPU `Pod`s and adds disaggregated
tokenization to any served shape: *TEPD* beside *Encode*, *TPD* beside a *prefill/decode (PD)*
pair, and *TS* beside a *Server* role. Admission allows one *Tokenize* role per deployment, always
beside a serving shape and always with a router; see
[Tokenize role](/gpustack-operator/main/docs/modules/model-deployment/configuration/index.md#tokenize-role) for the full role contract.

### TEPD configuration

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
    image: gpustack/runner:cuda13.0-vllm0.34.0  # must meet the Encode matrix version floor
  router:
    name: llm-d-router  # required: its token producer calls the Tokenize Service
  roles:
    - name: tokenize
      kind: Tokenize  # CPU-only render server; at most one per deployment
      replicas: 2  # scales on CPU, independent of the GPU roles
      # Optional CPU image override. A non-runner image needs an explicit engineVersion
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

The GPU roles keep every rule in [Configuration](#configuration) and
[Supported serving configurations](#supported-serving-configurations). On vLLM the operator runs
`vllm launch render <model>` in the *Tokenize* `Pod`s: it loads tokenizer and config files without
model weights, serves `/v1/*/render` with `/health` probes, and renders no KV-transfer, KV-events,
encoder-cache or engine-sentinel configuration, so GPU roles need no `--enable-scale-out`.

`SGLang` ships no managed render server, so its *Tokenize* role must take over with
*`roles[].command`*; a take-over *Tokenize* role is also allowed on vLLM.

### Request flow

Under `llm-d-router` + vLLM, the router wires its `token-producer` (`vllm.url`) to the *Tokenize*
`Service` (`<deployment>-<role>`):

- The producer calls `/v1/*/render` and reads `token_ids` plus the multimodal features
  (`mm_hashes`, `mm_placeholders`).
- On single-`Pod` DP *TEPD*, *Prefill* publishes KV events, so the router scores replicas with
  `precise-prefix-cache-producer` and the deployment reports `KVEventsPublishing=True`
  (`Publishing`). Multi-`Pod` DP keeps `approx-prefix-cache-producer`.
- Text-only prompts forward the rendered IDs: `forward-prompt-token-ids` in `epp.yaml`
  (`trustCallerTokenIDs: false`) and `--forward-prompt-token-ids` on the decode sidecar, so GPU
  workers skip re-tokenization.
- Multimodal prompts skip token-ID injection and traverse *Encode* → *Prefill* → *Decode* as in
  *EPD*.

Two upstream limits hold: `llm-d-router` still invokes *Encode* on every multimodal request, even
when a warm KV prefix already covers the image, and `@` in *`spec.model.name`* is refused on
single-`Pod` DP *TEPD*, because KV event topics (`kv@pod@<model>`) split on `@`.

### Placement and status

*Tokenize* `Pod`s schedule through kube-scheduler alone, with no Kueue `Pod` group, and carry soft
hostname preferences toward their router
([Role placement preferences](#role-placement-preferences)).

*`status.roleSummary`* orders *Tokenize* first: `1R2T1E1P1D` reads one ready router replica, two
*Tokenize* replicas and one of each GPU role. *Tokenize* counts in `RoleKindsReady`, and its
scale-down follows the same bounded withdrawal, drain and settle window as *Encode*
([Replica drain and retirement](#replica-drain-and-retirement)).

## Supported serving configurations

Admission accepts only these combinations:

| Router | Engine | Platform | Encoder transfer | Minimum version |
|---|---|---|---|---|
| `llm-d-router` | `vLLM` | `nvidia` | `ECCPUConnector` over NIXL | `0.30.0` |
| `llm-d-router` | `vLLM` | `amd` (ROCm) | `ECCPUConnector` over NIXL | `0.30.0` |
| `llm-d-router` | `vLLM` | `ascend` | `ECExampleConnector` over shared volume | `0.30.0rc1` |
| `vllm-router` | `vLLM` | `nvidia` | `ECCPUConnector` over NIXL | `0.30.0` |
| `vllm-router` | `vLLM` | `amd` (ROCm) | `ECCPUConnector` over NIXL | `0.30.0` |
| `llm-d-router` | `SGLang` | `nvidia` | `encoder-urls` | `0.5.10` |
| `llm-d-router` | `SGLang` | `amd` (ROCm) | `encoder-urls` | `0.5.10` |
| `llm-d-router` | `SGLang` | `ascend` | `encoder-urls` | `0.5.10` |
| `sgl-router` | `SGLang` | `nvidia` | `encoder-urls` | `0.5.10` |
| `sgl-router` | `SGLang` | `amd` (ROCm) | `encoder-urls` | `0.5.10` |
| `sgl-router` | `SGLang` | `ascend` | `encoder-urls` | `0.5.10` |
| `sglang-gateway` | `SGLang` | `nvidia` | `encoder-urls` | `0.5.10` |
| `sglang-gateway` | `SGLang` | `amd` (ROCm) | `encoder-urls` | `0.5.10` |
| `sglang-gateway` | `SGLang` | `ascend` | `encoder-urls` | `0.5.10` |

### Version and configuration limits

Apply the image floor to *`spec.engine.image`* or *`roles[].image`*. Unlike text-only *prefill/decode
(PD)*, `llm-d-router` uses its built-in token estimator for *EPD*, so do not add
`--enable-scale-out` ([Router token counting](/gpustack-operator/main/docs/modules/model-deployment/prefill-decode/index.md#router-token-counting)). See
[Router compatibility](/gpustack-operator/main/docs/modules/model-deployment/prefill-decode/index.md#router-compatibility) for
explicit parallelism flag rules.

### NVIDIA and AMD vLLM

Runs `ECCPUConnector` over NIXL behind `llm-d-router` or `vllm-router` with no shared volume. See
[NIXL embedding transfer](#nixl-embedding-transfer) for buffer and port rules.

### vLLM on Ascend

Uses `ECExampleConnector` over a shared volume because Ascend lacks a NIXL host-copy path.
vLLM-Ascend `0.30.0rc1` is the floor for clean `--mm-encoder-only` startup and per-rank NPU cache
pinning under *tensor parallelism (TP)*. Published 910B tag: `cann9.1-910b-vllm0.30.0`; set
*`roles[].image`* for other Ascend variants.

### SGLang

SGLang uses address-based encoding without an encoder-cache connector. *Encode* runs
`--encoder-only`; *Prefill* runs `--language-only` and dials `--encoder-urls` (the *Encode*
`Service`), listening on registration port `8997` (reserved by admission on *Prefill*) with widened
startup probes.

Send traffic only to *`status.endpoint`* (the router `Service`). The plain deployment `Service`
(`<name>`) hits *Prefill* directly without a router `bootstrap_room`, returning `HTTP 400`
(`Invalid bootstrap_room`) on SGLang `0.5.18`.

### Unsupported configurations

| Candidate | Status |
|---|---|
| `ECMooncakeConnector` | Refused: requires static prefiller addresses and unsupported by decode sidecar |
| `ECMemcacheConnector` | Not configured by operator |
| `ECCPUConnector` on Ascend | Refused: no NPU-to-host NIXL copy path or NIXL package |
| `vllm-router` on Ascend | Refused: vLLM-Ascend requires `llm-d-router`'s `nixlv2` decode sidecar |

## Encoder-cache connectors

### Shared volume transfer

`ECExampleConnector` passes embeddings through a shared `ReadWriteMany` PVC attached via
*`roles[].additionalVolumes`* on both *Encode* and *Prefill* with matching *`claimName`*,
*`mountPath`* and *`subPath`*. Keep the *Encode* mount writable (`readOnly: false`).

The connector has no file locking or expiry, and storage latency adds transfer delay. The operator
omits `VLLM_USE_V2_MODEL_RUNNER` because vLLM-Ascend V2 has no multimodal encoder path.

### NIXL embedding transfer

`ECCPUConnector` transfers embeddings between `Pod`s over NIXL. The operator defaults
`VLLM_USE_V2_MODEL_RUNNER=1` on both roles for `vLLM < 0.34.0` (omitted at `>= 0.34.0`, where the
variable was removed upstream) and renders an untuned 1 GiB host buffer (`ec_cpu_bytes`) in
`--ec-transfer-config`.

*Encode* sets `VLLM_EC_SIDE_CHANNEL_HOST` to *`status.podIP`* and defaults
`VLLM_EC_SIDE_CHANNEL_PORT=5601` (overridable in *`roles[].env`*, including `0` for an ephemeral
port). Admission checks HTTP port conflicts on *Encode* (`ports` or `--port`) against the effective
side-channel port (skipping the check when `0`); `ECExampleConnector` reserves no side-channel port.

### Operator-owned keys

Admission refuses operator-owned encoder keys in any spelling the engine accepts (see
[Operator-owned keys](/gpustack-operator/main/docs/modules/model-deployment/configuration/index.md#operator-owned-keys)):

- **vLLM**: `--ec-transfer-config`, plus `VLLM_EC_SIDE_CHANNEL_HOST` under `ECCPUConnector`
  (`VLLM_USE_V2_MODEL_RUNNER` and `VLLM_EC_SIDE_CHANNEL_PORT` are defaulted, not owned).
- **SGLang**: `--encoder-only`, `--language-only`, `--encoder-urls` and `--encoder-bootstrap-port`.

Four vLLM *Encode* flags are **defaulted** (user *`extraArgs`* wins): `--enforce-eager`,
`--no-enable-prefix-caching`, `--max-num-batched-tokens` and `--mm-encoder-only`. `--enforce-eager`
avoids empty language-model graph capture on V1 `GPUModelRunner` (`ECExampleConnector`) and is
never defaulted on *Prefill*, *Decode* or *Server*; do not copy it onto language roles.

## Operations

### Role placement preferences

Deployments with an *Encode* role add soft hostname anti-spread preferences (matching
`modeldeployment.gpustack.ai/role-kind` within the deployment); tight clusters still schedule
across nodes:

| Replica | Co-location target | Weight |
|---|---|---:|
| *Prefill* | *Decode* | 100 |
| *Decode* | *Prefill* | 100 |
| *Encode* | *Prefill* | 50 |
| *Prefill* | *Encode* | 50 |
| *Tokenize* | Router | 50 |
| Router | *Tokenize* | 50 |

*Prefill* and *Decode* exchange KV cache on every request and get higher weight than *Encode* →
*Prefill* embeddings. A *Tokenize* role never dials *Prefill*, so both of its terms target the
deployment's router `Deployment`, and they render even without *Encode*.

### Request routing across roles

Send client traffic to *`status.endpoint`*. *Encode* `Pod`s are excluded from the deployment
`Service`, *`status.endpoint`* and KV-event discovery:

- **`llm-d-router` + vLLM**: Selects an encoder for media requests; the decode sidecar coordinates
  transfer.
- **`vllm-router` + vLLM**: Drives *Encode*, *Prefill* and *Decode* directly via `--epd-config`.
- **SGLang**: *Prefill* calls *Encode* directly; the router adds no *Encode* stage.

*Tokenize* `Pod`s share the exclusions and serve only the router's render calls
([Tokenizer routing](/gpustack-operator/main/docs/modules/model-deployment/routing/index.md#tokenizer-routing)). See
[Encode stage routing](/gpustack-operator/main/docs/modules/model-deployment/routing/index.md#encode-stage-routing) for full router behavior.

### Replica drain and retirement

*Encode* exports no in-flight request gauges, so retirement uses a fixed window: `30 s` withdrawal,
`240 s` drain (`Draining`) and `30 s` settle before `Pod` deletion. Transfers still in flight when
the window ends fail at the client.

### Deployment upgrades

Upgrading the operator does not roll existing *Server* or *PD* deployments without an *Encode* role.
Role kinds are frozen after creation; create a new `ModelDeployment` to adopt *EPD*.

## Results

An 8 × NVIDIA H100 80 GB HBM3 capture compared 1-GPU aggregated serving, 2-GPU *PD* and 3-GPU *EPD*
over TCP and ConnectX-7 InfiniBand *RDMA*. Under small uniform prompts, 1-GPU aggregated serving
kept the lowest first-token latency and highest per-GPU efficiency, while *EPD* isolated heavy
vision encoding and cut long-prompt *ITL* tails. See
[Encode, Prefill and Decode Benchmark](/gpustack-operator/main/docs/modules/model-deployment/encode-prefill-decode-benchmark/index.md).

---

**See also** — [Model Deployment Configuration](/gpustack-operator/main/docs/modules/model-deployment/configuration/index.md) (base fields and admission rules) ·
[Prefill and Decode](/gpustack-operator/main/docs/modules/model-deployment/prefill-decode/index.md) (pairing *prefill* and *decode* roles) ·
[Encode, Prefill and Decode Benchmark](/gpustack-operator/main/docs/modules/model-deployment/encode-prefill-decode-benchmark/index.md) (measured latency and throughput) ·
[Engine Compatibility](/gpustack-operator/main/docs/modules/model-deployment/engine-versions/index.md) (supported version floors) ·
[Model Deployment Routing](/gpustack-operator/main/docs/modules/model-deployment/routing/index.md) (router selection and endpoint eligibility) ·
[EPD Walkthrough](/gpustack-operator/main/docs/walkthroughs/model-deployment/encode-prefill-decode/index.md) (deployment and multimodal checks)

**Next** → [Model Deployment Routing](/gpustack-operator/main/docs/modules/model-deployment/routing/index.md) — choose a routing policy and inspect candidate endpoints.
