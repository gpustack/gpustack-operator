# Engine Compatibility

Verify engine, Mooncake and transport compatibility before choosing container images.
**Engines below the listed minimums are unsupported.** Upgrade before diagnosing failures on an
older engine release.

## Contents

- [Minimum versions](#minimum-versions)
- [Engine version resolution](#engine-version-resolution)
- [Transport compatibility](#transport-compatibility)
- [Remote weight loading](#remote-weight-loading)
- [Limitations](#limitations)

## Minimum versions

The matrix covers aggregated serving, *prefill/decode (PD)*, *encode/prefill/decode (EPD)* and
disaggregated-tokenization (*Tokenize*) configurations.

| Engine | Configuration | Minimum | Mooncake client | Store members |
|---|---|---|---|---|
| vLLM | alone | `0.29.0`; behind `llm-d-router`, `--enable-scale-out` is also required on `0.30.0`+ | `0.3.13.post1` (`0.29.0`–`0.33.0`); `0.3.14` (`>= 0.34.0`) | — |
| vLLM | *prefill/decode*, direct transfer over `tcp` | `0.29.0`; behind `llm-d-router`, `--enable-scale-out` is also required on `0.30.0`+ | `0.3.13.post1` (`0.29.0`–`0.33.0`); `0.3.14` (`>= 0.34.0`) | — |
| vLLM | with a Mooncake store, alone or as a pair | `0.29.0`; behind `llm-d-router`, `--enable-scale-out` is also required on `0.30.0`+ | `0.3.13.post1` (`0.29.0`–`0.33.0`); `0.3.14` (`>= 0.34.0`) | `0.3.14` for `>= 0.34.0` ([default store image](/gpustack-operator/v0.14.0-rc3/docs/modules/kv-cache/backend/index.md#backend-images)); `0.3.13.post1` for `0.29.0`–`0.33.0` |
| vLLM-Ascend | alone | `0.23.0`; behind `llm-d-router`, `--enable-scale-out` is also required on `0.30.0rc1`+ | `0.3.11.post1` (`0.23.0`–`0.30.0`); `0.3.14` (`0.32.0`); `0.3.14.post1` (`>= 0.34.0`) | — |
| vLLM-Ascend | *prefill/decode*, direct transfer | `0.23.0`, behind `llm-d-router`; `--enable-scale-out` is also required on `0.30.0rc1`+ | `0.3.11.post1` (`0.23.0`–`0.30.0`); `0.3.14` (`0.32.0`); `0.3.14.post1` (`>= 0.34.0`) | — |
| vLLM-Ascend | with a Mooncake store, alone or as a pair | `0.23.0`; behind `llm-d-router`, `--enable-scale-out` is also required on `0.30.0rc1`+ | `0.3.11.post1` (`0.23.0`–`0.30.0`); `0.3.14` (`0.32.0`); `0.3.14.post1` (`>= 0.34.0`) | matching `-cann` store image (`0.3.11.post1-cann*` or `0.3.14-cann*`) |
| vLLM (Intel XPU) | alone | `0.27.1` (`vllm/vllm-openai-xpu:v0.27.1`; set `spec.engine.version` explicitly) | — (not bundled in upstream image) | — |
| vLLM (Intel XPU) | *prefill/decode*, direct transfer over `NIXL` | `0.27.1`, behind `vllm-router` or `llm-d-router` | — (defaults to `NIXL`; explicit `Mooncake` or shared store requires a custom TENT + XPU build) | — |
| SGLang | alone | `0.5.18`, run as the halves of a pair | `0.3.12.post1`–`0.3.13.post1` (`0.5.18`–`0.5.23`); `0.3.14` (`>= 1.0.0`) | — |
| SGLang | *prefill/decode*, direct transfer over `tcp` | `0.5.18` | `0.3.12.post1`–`0.3.13.post1` (`0.5.18`–`0.5.23`); `0.3.14` (`>= 1.0.0`) | — |
| SGLang | with a Mooncake store | `0.5.18`, run as a pair | `0.3.12.post1`–`0.3.13.post1` (`0.5.18`–`0.5.23`); `0.3.14` (`>= 1.0.0`) | `0.3.14` for `>= 1.0.0` ([default store image](/gpustack-operator/v0.14.0-rc3/docs/modules/kv-cache/backend/index.md#backend-images)); `0.3.13.post1` for `0.5.22`–`0.5.23`; `0.3.12.post1` for `0.5.18`–`0.5.20` |
| vLLM | *encode/prefill/decode*, direct transfer over NIXL (`ECCPUConnector`) | `0.30.0`, behind `llm-d-router` or `vllm-router`: NVIDIA CUDA or AMD ROCm | compiles its own | — |
| vLLM-Ascend | *encode/prefill/decode*, direct transfer (`ECExampleConnector`) | `0.30.0rc1`, behind `llm-d-router` | `0.3.11.post1`, the NPU build | — |
| SGLang | *encode/prefill/decode*, transfer by address (`encoder-urls`) | `0.5.10`, behind `sgl-router`, `llm-d-router`, or deprecated `sglang-gateway` | `0.3.12.post1` | — |
| vLLM | *Tokenize* render server, managed (`vllm launch render`), CPU-only | `0.19.0`, the upstream release that ships it | — | — |
| vLLM | workers executing *Tokenize*-forwarded `prompt_token_ids` | `0.27.0`, the upstream release that accepts them | — | — |
| SGLang | *Tokenize* | take-over only (`roles[].command`); no managed render server upstream | — | — |

### Engine image requirements

- **Render flag**: Non-*Encode* vLLM deployments without a *Tokenize* role need `--enable-scale-out`
  behind `llm-d-router` starting at vLLM `0.30.0` or vLLM-Ascend `0.30.0rc1`
  ([Router token counting](/gpustack-operator/v0.14.0-rc3/docs/modules/model-deployment/prefill-decode/index.md#router-token-counting)). Earlier `0.29.0`/`0.23.0`
  floors predate that dependency. A *Tokenize* role serves `/render` itself, so its GPU roles need
  no `--enable-scale-out` ([Tokenizer routing](/gpustack-operator/v0.14.0-rc3/docs/modules/model-deployment/routing/index.md#tokenizer-routing)).
- **Tokenize floor**: Pick a vLLM image carrying `vllm launch render` (`>= 0.19.0`) and, when the
  router forwards rendered IDs, workers that accept `prompt_token_ids` (`>= 0.27.0`); admission
  does not enforce these upstream floors. `SGLang` renders no managed *Tokenize* role; set
  *`roles[].command`* ([Disaggregated Tokenization](/gpustack-operator/v0.14.0-rc3/docs/modules/model-deployment/disaggregated-tokenization/index.md)).
- **Mooncake client and store**: Each runner image embeds its Mooncake client (ROCm images compile
  their own). Match `KVCacheBackend` members to the client's minor line: the default store image
  (`gpustack/mirrored-mooncake:0.3.14-cpu`) pairs with `vLLM >= 0.34.0` and `SGLang >= 1.0.0`, while
  older `0.3.13.post1` engines (`vLLM 0.29.0`–`0.33.0`, `SGLang 0.5.22`–`0.5.23`) pin
  `0.3.13.post1-cpu` ([Version compatibility](/gpustack-operator/v0.14.0-rc3/docs/modules/kv-cache/backend/index.md#version-compatibility)).
- **Intel XPU images**: Upstream `vllm/vllm-openai-xpu` images omit Mooncake, so Intel XPU *PD*
  defaults to `NIXL`; explicit `Mooncake` *PD* or *`spec.kvCache`* requires a custom TENT + XPU
  Mooncake build.
- **Direct transport defaults**: Listed runs moved KV over `tcp`, `NIXL` on Intel XPU, or `ascend`
  on vLLM-Ascend (which does not support direct `tcp`; see [Role links and connectors](/gpustack-operator/v0.14.0-rc3/docs/modules/model-deployment/prefill-decode/index.md#role-links-and-connectors)).
- **Encoder floor**: Pick an image meeting the [supported serving configurations](/gpustack-operator/v0.14.0-rc3/docs/modules/model-deployment/encode-prefill-decode/index.md#supported-serving-configurations)
  floor (`0.30.0` for NVIDIA/AMD `ECCPUConnector`, `0.30.0rc1` for Ascend `ECExampleConnector`,
  `0.5.10` for SGLang); admission does not enforce it.
- **Group-forward probe**: Verified on vLLM `0.25.1`/`0.29.0` (`cmpl-` + `request_id`) and SGLang
  `0.5.18`/`0.5.21` (`meta_info.id` = rid). On other releases, the probe still runs: `Verified`
  admits a member, `Unknown` keeps prior eligibility, and only a failed health check withdraws it
  ([Endpoint status](/gpustack-operator/v0.14.0-rc3/docs/modules/model-deployment/routing/index.md#endpoint-status)).

### Router image floors

When overriding *`spec.router.image`* or pinning router/sidecar settings, meet these minimum
image floors:

| Component | Minimum image | Compatibility notes |
|---|---|---|
| Managed routers (`llm-d-router`, `vllm-router`, `sgl-router`) | `gpustack/llm-router >= v0.6.1` | Required for `llm-d-router` [Fault resilience](/gpustack-operator/v0.14.0-rc3/docs/modules/model-deployment/routing/index.md#fault-resilience); earlier `v0.6.0` images crash-loop on `epp.yaml`. |
| `llm-d-router` *Decode* sidecar | `gpustack/mirrored-llm-d-router-disagg-sidecar >= v1.0.0` | Standing `v0.11.0` *Decode* `Pod`s stay compatible on basic *PD*/*EPD* and adopt `v1.1.0` on next trigger. |
| `llm-d-router` serving a *Tokenize* role | `gpustack/llm-router >= v0.6.5` | Bundles llm-d-router `v1.1.0` with `"forward-prompt-token-ids"` in `observer.SupportedPlugins`; earlier `v0.6.4` predates that patch and rejects `/observer/endpoints` on *Tokenize* profiles. |
| `llm-d-router` *Decode* sidecar forwarding token IDs | `gpustack/mirrored-llm-d-router-disagg-sidecar >= v1.1.0` | Adds `--forward-prompt-token-ids`; the bundled `v1.1.0` sidecar already carries it. |

## Engine version resolution

Managed roles (*`roles[].command`* empty) resolve an engine version from *`spec.roles[].engineVersion`*
or fall back to *`spec.engine.version`*. Admission backfills empty version fields automatically from
standard `gpustack/runner` image tags on both creation and update.

- **Custom or digest-only images**: Set *`spec.engine.version`* or *`roles[].engineVersion`*
  explicitly. Admission fails closed when a managed role uses an unparseable image without a version,
  including when a role overrides *`roles[].image`* with a different unparseable image while leaving
  *`roles[].engineVersion`* empty.
- **Runner tag agreement**: If you update a `gpustack/runner` image while leaving a stale explicit
  version, admission refuses the update. Update or clear the version field alongside the image.
- **Milestone comparison**: Gates compare `(major, minor, patch)` tuples, so pre-release tags such
  as `0.30.0rc1` or `0.34.0rc0` satisfy their release line (`0.30.0` or `0.34.0`).
- **Tokenize parity**: A managed *Tokenize* role must share every managed serving and encoding
  role's release line. Pre-release suffixes on one line compare equal (`0.30.0` beside
  `0.30.0rc1`); admission refuses mixed lines and skips take-over roles
  ([Admission constraints](/gpustack-operator/v0.14.0-rc3/docs/modules/model-deployment/disaggregated-tokenization/index.md#admission-constraints)).
- **Empty stored version baseline**: In controller rendering, an empty stored version falls back to
  the `< 0.30.0` baseline without re-parsing container image tags.

### Version gates

| Version gate | Engine | Before | At/after |
|---|---|---|---|
| `0.30.0` | `vLLM-Ascend` | *PD* renders `MooncakeConnectorV1` (`prefill tp_size >= decode tp_size`) | *PD* renders `MooncakeConnectorV2` Pull mode (`max(tp_p, tp_d) % min(tp_p, tp_d) == 0`); mixed V1/V2 pairs refused |
| `0.31.0` | `vLLM`, `vLLM-Ascend` | `vllm-router` `kv_aware` policy refused at admission | `vllm-router` `kv_aware` admitted; emits KV events and `sha256_cbor` hash alignment |
| `0.34.0` | `vLLM` | `ECCPUConnector` defaults `VLLM_USE_V2_MODEL_RUNNER=1` and `VLLM_EC_SIDE_CHANNEL_PORT=5601` | `VLLM_USE_V2_MODEL_RUNNER` omitted; `VLLM_EC_SIDE_CHANNEL_PORT=5601` remains defaulted (overridable, including `0`) |

## Transport compatibility

The shared-store path uses `KVCacheBackend.spec.transport.protocol`. The direct *PD* path selects
`Mooncake`, `NIXL` or `HIXL` through *`spec.kvTransfer.backend`*
([Direct KV transports](/gpustack-operator/v0.14.0-rc3/docs/modules/model-deployment/prefill-decode/index.md#direct-kv-transports)). Admission refuses
deployments whose store and direct paths request incompatible fabrics. A cell reads **Admitted** when
admission does not refuse the combination.

| Transport (API/Mooncake) | Engine | Store path |
|---|---|---|
| `TCP` / `tcp` | vLLM | **Works**, default images; beside a direct path it keeps its store connections open and did not [run out of ports](#limitations) where measured |
| `TCP` / `tcp` | SGLang | **Works**, with a store image on [its client's line](#minimum-versions); beside a direct path, [it runs out of ports](#limitations) unless [`model-deployment-tcp-tw-reuse`](#limitations) is on |
| `TCP` / `tcp` | vLLM-Ascend | **Not supported**: refused at admission; store client accepts `CANN` only |
| `RDMA` / `rdma` | vLLM | **Admitted** |
| `RDMA` / `rdma` | SGLang | **Admitted** |
| `RDMA` / `rdma` | vLLM-Ascend | **Not supported**: refused at admission, as for `TCP` |
| `EFA` / `efa` | vLLM | **Own image**: requires an [EFA build of Mooncake](/gpustack-operator/v0.14.0-rc3/docs/modules/rdma/operations/index.md#efa-engine-images) in the engine; default store image |
| `EFA` / `efa` | SGLang | **Not supported**: [no EFA build serves SGLang](/gpustack-operator/v0.14.0-rc3/docs/modules/rdma/operations/index.md#sglang-and-efa) |
| `EFA` / `efa` | vLLM-Ascend | **Not supported**: refused at admission, as for `TCP` |
| `CANN` / `ascend` | vLLM | **Not supported**: CUDA client has no Ascend transport |
| `CANN` / `ascend` | SGLang | **Admitted** |
| `CANN` / `ascend` | vLLM-Ascend | **Admitted**; members need [an image carrying CANN](/gpustack-operator/v0.14.0-rc3/docs/modules/kv-cache/backend/index.md#backend-images) |
| `ROCM` / `hip` | vLLM, SGLang | **Admitted** |
| `ROCM` / `hip` | vLLM-Ascend | **Not supported**: refused at admission, as for `TCP` |
| `MUSA`, `MACA` / `musa`, `maca` | vLLM, SGLang, vLLM-Ascend | **Admitted** |

Direct-path observations apply only to the named configurations:

- **Mooncake TCP**: Verified on default vLLM and SGLang images. SGLang can
  [exhaust ephemeral ports](#limitations) unless `model-deployment-tcp-tw-reuse` is enabled.
- **Mooncake RDMA**: Verified with vLLM on InfiniBand H100 SXM5 in
  [Prefill and Decode Benchmark](/gpustack-operator/v0.14.0-rc3/docs/modules/model-deployment/prefill-decode-benchmark/index.md#infiniband-rdma-comparison) and
  [Encode, Prefill and Decode Benchmark](/gpustack-operator/v0.14.0-rc3/docs/modules/model-deployment/encode-prefill-decode-benchmark/index.md#infiniband-rdma-comparison).
- **EFA**: Requires an [EFA engine build](/gpustack-operator/v0.14.0-rc3/docs/modules/rdma/operations/index.md#efa-engine-images) (default store
  image includes EFA).
- **vLLM-Ascend direct**: Verified on `cann9.1-910b-vllm0.23.0` behind `llm-d-router`. Stores on
  Ascend require CANN members ([image carrying CANN](/gpustack-operator/v0.14.0-rc3/docs/modules/kv-cache/backend/index.md#backend-images)).

## Remote weight loading

`--load-format model-transfer` loads verified tensors from a prepared remote source while keeping
each engine's parameter mapping and sharding. vLLM and vLLM-Ascend use the vLLM general load-format
plugin; SGLang uses `.pth` CLI and `LoadFormat` hooks. See
[Remote Weight Delivery](/gpustack-operator/v0.14.0-rc3/docs/modules/model-delivery/remote/index.md) for configuration.

| Engine | Adapter entry | Qualification state |
|---|---|---|
| vLLM | `NativeModelTransferLoader`, `--load-format model-transfer` on CUDA | H100 loading and inference observed for full-resident and paged 80B sources and full-resident 235B broadcast; production qualification remains open |
| vLLM-Ascend | `NativeModelTransferLoader` through vLLM general plugin with `vllm_ascend` (requires CANN 9.2+ image with Python `hixl`, e.g. `cann9.2-910b-vllm0.30.0`) | Loading and inference measured on two Ascend 910B2 nodes for Qwen3-8B, Qwen3.6-35B-A3B and Qwen3-235B-A22B-W8A8; managed HIXL admitted by default; production qualification remains open |
| SGLang | `NativeSGLangModelTransferLoader`, `--load-format model-transfer` via `.pth` CLI and `LoadFormat` hooks (requires CANN 9.2+ image on Ascend for Python `hixl`) | H100 80B loading and inference observed; Ascend covers CLI, `LoadFormat`, probe and session-open, with full loading qualification open |

A CUDA capture does not qualify Ascend or ROCm. Under delivery policy `Require`, an unqualified
engine and pool combination blocks instead of falling back.

### Ascend (HIXL)

See [Ascend benchmark](/gpustack-operator/v0.14.0-rc3/docs/modules/model-delivery/remote/index.md#ascend-hixl) for same-node and cross-node load
times. CANN 9.2 adds Python `hixl` (`/usr/local/Ascend/cann-9.2.0/python/site-packages/hixl`)
beside `libcann_hixl.so`; CANN 9.0 images lack Python `hixl`, so `load_runtime()` fails closed with
`RuntimeUnavailableError`.

## Limitations

- **SGLang store RAM**: SGLang with a store enables `--enable-hierarchical-cache` (or
  `--disaggregation-decode-retraction-backup cpu_tensor` on *Decode*) and allocates pinned host
  RAM. Size node RAM above the engine heap plus that pool
  ([KV Cache Pools and Bindings](/gpustack-operator/v0.14.0-rc3/docs/modules/kv-cache/pool/index.md)).
- **SGLang *PD* TCP port exhaustion**: SGLang *Prefill* opens a new TCP connection per transfer to
  *Decode* and each store member. Ephemeral sockets left in `TIME-WAIT` exhaust container ports,
  after which requests fail (`503` `No available prefill workers` without a store) until engine
  `Pod`s restart.
- **Mitigation (`model-deployment-tcp-tw-reuse`)**: Prevented exhaustion across 1,905 sequential
  requests on SGLang `0.5.18` with a store (~19,500 `TIME-WAIT` sockets). First add
  `allowedUnsafeSysctls: ["net.ipv4.tcp_tw_reuse"]` to `KubeletConfiguration` on every eligible
  node (otherwise *Prefill* `Pod`s fail with `SysctlForbidden`), then patch the `Setting`:

```bash
kubectl -n gpustack-system patch setting model-deployment-tcp-tw-reuse \
  --type merge -p '{"spec":{"value":"true"}}'
```

- **Port range**: Widening `ip_local_port_range` only delays exhaustion.
- **vLLM comparison**: vLLM reuses transfer connections and held at most 9 `TIME-WAIT` sockets
  without a store and at most 16 with a `TCP` store.

---

**See also** — [Model Deployment Configuration](/gpustack-operator/v0.14.0-rc3/docs/modules/model-deployment/configuration/index.md) (fields that reference these images) ·
[Prefill and Decode](/gpustack-operator/v0.14.0-rc3/docs/modules/model-deployment/prefill-decode/index.md) (pairing *prefill* and *decode* roles) ·
[Encode, Prefill and Decode](/gpustack-operator/v0.14.0-rc3/docs/modules/model-deployment/encode-prefill-decode/index.md) (*encode*, *prefill* and *decode* disaggregation) ·
[Disaggregated Tokenization](/gpustack-operator/v0.14.0-rc3/docs/modules/model-deployment/disaggregated-tokenization/index.md) (CPU-only *Tokenize* role configuration and operations) ·
[KV Cache Backend](/gpustack-operator/v0.14.0-rc3/docs/modules/kv-cache/backend/index.md) (store version alignment) ·
[RDMA Operations](/gpustack-operator/v0.14.0-rc3/docs/modules/rdma/operations/index.md) (fabric devices and EFA engine images)

**Next** → [Prefill and Decode](/gpustack-operator/v0.14.0-rc3/docs/modules/model-deployment/prefill-decode/index.md) — pair *prefill* and *decode* roles behind a router.
