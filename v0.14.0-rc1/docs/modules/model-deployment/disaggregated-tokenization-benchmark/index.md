# Disaggregated Tokenization Benchmark

On 4 × NVIDIA L40S 48 GB across two GPU `Node`s and one CPU `Node` over cross-node TCP, equal
3-GPU *encode/prefill/decode (EPD)* (`1R1E1P1D`) and *tokenize/encode/prefill/decode (TEPD)*
(`1R2T1E1P1D`) completed 19 cells and **308/308 measured requests per configuration with zero
errors**.

Offloading `/v1/*/render` to two CPU *Tokenize* `Pod`s added **+1.5% to +7.1%** *time to first
token (TTFT)* p50 overhead at concurrency 1, while lowering *TTFT* and raising output throughput
at higher multimodal concurrency (`2k` `c=8` **-14.9%**, `8k` `c=4` **-60.2%** cold-cache re-run,
`repeated_4k_c8` **-23.2%**) and on `8k` text prompts (**-12.7%** at `c=4`, **-12.6%** at `c=8`).
[Disaggregated Tokenization](/gpustack-operator/v0.14.0-rc1/docs/modules/model-deployment/disaggregated-tokenization/index.md) defines the role and router contract.

## Contents

- [Summary](#summary)
- [Environment](#environment)
- [Results](#results)
- [Verification](#verification)
- [Limitations](#limitations)

## Summary

- **Choose *TEPD*** when high-concurrency multimodal prompts, repeated-image reuse at concurrency
  8 or `8k` text-only prompts dominate and dedicated CPU capacity is available for *Tokenize*
  `Pod`s.
- **Choose *EPD*** when single-request latency (`c=1`), `4k` text-only latency or mixed concurrent
  vision and decode throughput matters most on cross-node TCP.

### Benefits

- On `8k` text prompts, `forward-prompt-token-ids` cut *TTFT* p50 by **12.7%** at concurrency 4
  and **12.6%** at concurrency 8 while raising output throughput **+4.7%** and **+3.6%**.
- At higher multimodal concurrency, *TEPD* cut *TTFT* p50 by **14.9%** at `2k` concurrency 8,
  **23.2%** on `repeated_4k_c8`, and **60.2%** on the cold-cache `8k` concurrency-4 re-run.
- Both configurations kept an equal 3-GPU serving budget and completed **308/308 measured
  requests** with zero errors.

### Trade-offs

- At concurrency 1, the HTTP `/v1/chat/completions/render` hop (**96.750 ms** mean across `362`
  calls) added **+1.5% to +7.1%** to *TTFT* p50 across all four image sizes.
- On `4k` text prompts, hop overhead outweighed tokenization savings on *TTFT* p50 (**+12.4%** at
  `c=4`, **+7.9%** at `c=8`), and `1k` concurrency-8 multimodal *TTFT* p50 regressed **+54.2%**.
- Mixed Suite 2 traffic finished in `24.985 s` on *TEPD* versus `23.321 s` on *EPD*, lowering
  combined output throughput by **5.7%** (`88.613` versus `93.949 tok/s`).

## Environment

| Property | Captured value |
|---|---|
| Cluster | Managed Kubernetes v1.35.12; 1 CPU `Node` (8 vCPU, 32 GiB RAM) + 2 GPU `Node`s |
| Hardware | 4 × NVIDIA L40S 48 GB total (2 × L40S per GPU `Node`), cross-node TCP |
| Runner | `gpustack/runner:cuda13.0-vllm0.34.0` (CUDA runner ran `vllm launch render` GPU-less) |
| Router | `llm-d-router` v1.1.0 (observer `forward-prompt-token-ids` allowlist patch); sidecar v1.1.0 |
| Model | `Qwen/Qwen2.5-VL-7B-Instruct`, revision `cc594898137f460bfe9f0759e9844b3ce807cfb5` |
| Model delivery | `ModelArtifact` + `ModelPrefetch` (`Node` on GPU `Node`s; metadata-only CSI on *Tokenize*) |
| Engine limits | `--max-model-len 16384`, `--gpu-memory-utilization 0.85`, *tensor parallelism (TP)* = 1 per GPU role |

### Configuration

Both configurations allocated three serving GPUs with NIXL KV transfer and `ECCPUConnector` over
cross-node TCP, with no *remote direct memory access (RDMA)* interface attached. The CUDA runner
started `vllm launch render` GPU-less on CPU `Node`s, returning HTTP 200 on `/health` and
`/metrics` with zero `vllm:*` inference gauges.

| Configuration | Role summary | Serving GPUs | CPU *Tokenize* | Prefix and forwarding |
|---|---|---:|---|---|
| *EPD* | `1R1E1P1D` | 3 × L40S | None | `approx-prefix-cache-producer`; no token forwarding |
| *TEPD* | `1R2T1E1P1D` | 3 × L40S | 2 × (`2 vCPU / 8 GiB`) | `precise-prefix-cache-producer`, `KVEventsPublishing=True`, `forward-prompt-token-ids` |

### Workload suites

Four suites ran against `Qwen/Qwen2.5-VL-7B-Instruct` across 19 cells (308 measured requests per
configuration):

- **Suite 1 (multimodal context scaling)**: `1k`, `2k`, `4k` and `8k` contexts varied image size
  (`896`, `1260`, `1792` px) and text target (`256`–`4,392` tokens) with a `128`-token output
  limit, measuring `1,303`–`8,515` prompt tokens (8, 12 and 24 requests at `c=1`, `c=4` and `c=8`).
- **Suite 2 (mixed vision and decode)**: `concurrent_decode_1k` (`1,047`–`1,051` tokens) and
  `heavy_vision_4k` (`4,520`–`4,522` tokens) ran concurrently at concurrency 4 (12 requests per
  stream).
- **Suite 3 (repeated images)**: reused one `1792 × 1792` image (`4,518`–`4,522` tokens) at
  concurrencies 4 and 8 (12 and 24 requests).
- **Suite 4 (long-context text)**: text-only prompts (`4,128`–`4,130` and `8,224`–`8,226` observed
  tokens, `128`-token output cap) at concurrencies 4 and 8 (12 and 24 requests per length) to
  isolate `forward-prompt-token-ids`.

### Measurement method

Each configuration ran once sequentially across all 19 cells, completing **308/308 measured
requests per configuration with zero errors** (warm-up requests were excluded from latency
summaries). The `8k` `c=4` *TEPD* cell is a clean cold-cache re-run taken after a client stream
drop by deleting and recreating the *Prefill* `Pod`.

*Time per output token (TPOT)* measures per-request generation time per token, and *inter-token
latency (ITL)* measures gaps between streamed tokens. Bold values mark lower latency or higher
throughput within each matched workload and concurrency; tied values stay plain.

## Results

### Suite 1: Multimodal context scaling

![TTFT p50 and output throughput by concurrency for EPD and TEPD over cross-node TCP, four multimodal contexts](/gpustack-operator/v0.14.0-rc1/docs/assets/diagrams/disaggregated-tokenization-benchmark-multimodal.svg)

At concurrency 1, *TEPD* added **+1.5% to +7.1%** to *TTFT* p50 across all four image sizes, while
higher concurrency cut *TTFT* p50 at `1k` `c=4` (**-51.2%**), `2k` `c=8` (**-14.9%**), `4k` `c=4`
(**-5.8%**) and the cold-cache `8k` `c=4` re-run (**-60.2%**) while regressing `1k` `c=8`
(**+54.2%**).

| Workload | Concurrency | Configuration | Requests | *TTFT* p50 (ms) | *TTFT* p95 (ms) | *TPOT* p50 (ms) | *ITL* p99 (ms) | Output (tok/s) | Throughput (req/s) |
|---|---:|---|---:|---:|---:|---:|---:|---:|---:|
| `1k` | 1 | *EPD* | 8/8 | **683.229** | **718.194** | **20.182** | 23.820 | 38.522 | **0.331** |
| `1k` | 1 | *TEPD* | 8/8 | 727.175 | 756.061 | 20.185 | **23.658** | **38.643** | 0.313 |
| `1k` | 4 | *EPD* | 12/12 | 2,136.372 | 2,240.410 | **21.132** | **24.233** | 99.482 | 0.890 |
| `1k` | 4 | *TEPD* | 12/12 | **1,042.451** | **2,083.160** | 21.228 | 27.339 | **121.262** | **1.008** |
| `1k` | 8 | *EPD* | 24/24 | **1,959.763** | 4,156.817 | **21.195** | 26.107 | **180.965** | **1.536** |
| `1k` | 8 | *TEPD* | 24/24 | 3,022.809 | **3,841.897** | 21.409 | **24.644** | 160.619 | 1.392 |
| `2k` | 1 | *EPD* | 8/8 | **1,181.818** | **1,195.543** | 20.302 | 24.285 | **32.538** | 0.296 |
| `2k` | 1 | *TEPD* | 8/8 | 1,266.064 | 1,316.682 | 20.302 | **23.708** | 31.171 | **0.297** |
| `2k` | 4 | *EPD* | 12/12 | **3,065.401** | 3,916.292 | **21.363** | **24.869** | 76.285 | **0.718** |
| `2k` | 4 | *TEPD* | 12/12 | 3,124.845 | **3,536.814** | 21.546 | 25.563 | **81.957** | 0.712 |
| `2k` | 8 | *EPD* | 24/24 | 5,964.434 | 7,643.503 | **21.679** | **25.401** | 102.644 | 0.946 |
| `2k` | 8 | *TEPD* | 24/24 | **5,075.753** | **7,128.487** | 21.861 | 40.109 | **110.395** | **1.052** |
| `4k` | 1 | *EPD* | 8/8 | **2,023.699** | **2,037.568** | **20.430** | 24.089 | 22.915 | **0.269** |
| `4k` | 1 | *TEPD* | 8/8 | 2,053.759 | 2,067.444 | 20.431 | **23.732** | **24.005** | 0.253 |
| `4k` | 4 | *EPD* | 12/12 | 6,499.227 | 6,913.056 | **21.917** | **24.157** | 39.244 | 0.466 |
| `4k` | 4 | *TEPD* | 12/12 | **6,120.735** | **6,452.851** | 21.976 | 25.824 | **42.504** | **0.492** |
| `4k` | 8 | *EPD* | 24/24 | **10,016.907** | 13,961.242 | **22.091** | 26.182 | 52.768 | 0.628 |
| `4k` | 8 | *TEPD* | 24/24 | 10,126.997 | **11,664.375** | 22.441 | **26.127** | **56.262** | **0.650** |
| `8k` | 1 | *EPD* | 8/8 | **4,054.185** | **4,268.154** | 20.762 | 24.110 | **17.582** | **0.158** |
| `8k` | 1 | *TEPD* | 8/8 | 4,311.882 | 4,488.190 | **20.761** | **23.797** | 17.425 | 0.149 |
| `8k` | 4 | *EPD* | 12/12 | 13,553.832 | 13,831.262 | 23.190 | **26.116** | 27.513 | 0.250 |
| `8k` | 4 | *TEPD* | 12/12 | **5,389.809** | **6,248.419** | **22.644** | 26.891 | **57.137** | **0.495** |
| `8k` | 8 | *EPD* | 24/24 | 23,072.472 | 26,668.541 | **23.971** | **28.170** | **35.905** | **0.329** |
| `8k` | 8 | *TEPD* | 24/24 | **22,661.350** | **25,549.780** | 24.552 | 28.894 | 35.713 | 0.323 |

### Suite 2: Mixed vision and decode

Both streams shared mixed windows of `23.321 s` on *EPD* (`93.949 tok/s` combined output) and
`24.985 s` on *TEPD* (`88.613 tok/s` combined output, **-5.7%**). *EPD* kept lower *TTFT* p50 and
higher output throughput on both streams, while *TEPD* lowered *TPOT* p50 and *ITL* p99 slightly
on `heavy_vision_4k`.

| Workload | Concurrency | Configuration | Requests | *TTFT* p50 (ms) | *TTFT* p95 (ms) | *TPOT* p50 (ms) | *ITL* p99 (ms) | Output (tok/s) | Throughput (req/s) |
|---|---:|---|---:|---:|---:|---:|---:|---:|---:|
| `concurrent_decode_1k` | 4 | *EPD* | 12/12 | **3,834.996** | **6,474.801** | **21.056** | **27.147** | **61.018** | **0.515** |
| `concurrent_decode_1k` | 4 | *TEPD* | 12/12 | 3,899.753 | 6,954.392 | 21.541 | 33.217 | 57.875 | 0.480 |
| `heavy_vision_4k` | 4 | *EPD* | 12/12 | **5,962.922** | **9,348.323** | 21.701 | 26.030 | **32.931** | **0.515** |
| `heavy_vision_4k` | 4 | *TEPD* | 12/12 | 6,205.886 | 9,515.357 | **21.654** | **25.549** | 30.738 | 0.480 |

### Suite 3: Repeated images

Reusing one `1792 × 1792` image favored *EPD* at concurrency 4 (`800.809` versus `958.287 ms`
*TTFT* p50) and shifted to *TEPD* at concurrency 8, where *TEPD* cut *TTFT* p50 by **23.2%**
(`1,449.947` to **1,114.128 ms**) and raised output throughput by **+4.0%** (`185.827` to
**193.326 tok/s**).

| Workload | Concurrency | Configuration | Requests | *TTFT* p50 (ms) | *TTFT* p95 (ms) | *TPOT* p50 (ms) | *ITL* p99 (ms) | Output (tok/s) | Throughput (req/s) |
|---|---:|---|---:|---:|---:|---:|---:|---:|---:|
| `repeated_4k_c4` | 4 | *EPD* | 12/12 | **800.809** | **827.670** | **21.357** | 25.384 | **118.741** | **1.855** |
| `repeated_4k_c4` | 4 | *TEPD* | 12/12 | 958.287 | 1,013.749 | 21.439 | **23.347** | 110.268 | 1.723 |
| `repeated_4k_c8` | 8 | *EPD* | 24/24 | 1,449.947 | 1,628.508 | **21.421** | **25.746** | 185.827 | 2.904 |
| `repeated_4k_c8` | 8 | *TEPD* | 24/24 | **1,114.128** | **1,520.094** | 21.617 | 33.674 | **193.326** | **3.021** |

### Suite 4: Long-context text

![TTFT p50 and output throughput by concurrency for EPD and TEPD over cross-node TCP, 4k and 8k text prompts](/gpustack-operator/v0.14.0-rc1/docs/assets/diagrams/disaggregated-tokenization-benchmark-text.svg)

On `8k` text prompts, `forward-prompt-token-ids` cut *TEPD* *TTFT* p50 by **12.7%** at concurrency
4 and **12.6%** at concurrency 8 while raising output throughput **+4.7%** and **+3.6%**, whereas
`4k` text *TTFT* p50 stayed **+12.4%** and **+7.9%** higher because of `/render` hop overhead.

| Workload | Concurrency | Configuration | Requests | *TTFT* p50 (ms) | *TTFT* p95 (ms) | *TPOT* p50 (ms) | *ITL* p99 (ms) | Output (tok/s) | Throughput (req/s) |
|---|---:|---|---:|---:|---:|---:|---:|---:|---:|
| `text_4096_c4` | 4 | *EPD* | 12/12 | **4,121.513** | **5,360.087** | **21.659** | **24.930** | **61.726** | **0.561** |
| `text_4096_c4` | 4 | *TEPD* | 12/12 | 4,632.132 | 5,918.154 | 21.780 | 29.827 | 57.935 | 0.523 |
| `text_4096_c8` | 8 | *EPD* | 24/24 | **8,666.069** | 11,703.694 | 22.223 | **26.102** | 80.388 | 0.662 |
| `text_4096_c8` | 8 | *TEPD* | 24/24 | 9,350.005 | **10,996.171** | **22.136** | 27.532 | **81.280** | **0.669** |
| `text_8192_c4` | 4 | *EPD* | 12/12 | 4,398.249 | 7,868.910 | 22.259 | 26.915 | 57.289 | 0.501 |
| `text_8192_c4` | 4 | *TEPD* | 12/12 | **3,841.169** | **7,699.637** | **21.998** | **26.114** | **59.980** | **0.507** |
| `text_8192_c8` | 8 | *EPD* | 24/24 | 10,895.156 | **11,493.516** | 24.406 | 28.690 | 65.344 | 0.606 |
| `text_8192_c8` | 8 | *TEPD* | 24/24 | **9,519.172** | 13,547.720 | **23.838** | **28.086** | **67.668** | **0.641** |

## Verification

Stage execution counts from `ModelDeployment` router and role logs include warm-up traffic (`728`
router access lines on *EPD*; `764` on *TEPD*), confirming traffic reached every stage. Both
*Tokenize* replicas received `POST /v1/chat/completions/render` (`219` + `145` = `364` calls) and
served zero completion requests.

| Configuration | Role | Replicas | Completion calls | Render calls |
|---|---|---:|---:|---:|
| *EPD* | *Encode* | 1 | 264 | 0 |
| *EPD* | *Prefill* | 1 | 338 | 0 |
| *EPD* | *Decode* | 1 | 345 | 0 |
| *TEPD* | *Tokenize* | 2 | 0 | 364 |
| *TEPD* | *Encode* | 1 | 280 | 0 |
| *TEPD* | *Prefill* | 1 | 362 | 0 |
| *TEPD* | *Decode* | 1 | 362 | 0 |

The *TEPD* *Decode* sidecar routed **280** `encode-prefill-decode` requests and **84**
`prefill-decode` text requests. Router EPP telemetry recorded `362` `token-producer` calls
(`35.024 s` sum, **96.750 ms** mean), `362` `forward-prompt-token-ids` calls (`0.243 ms` sum),
`362` `precise-prefix-cache-producer` calls, `727` KV-cache event messages (`12,721` forwarded
hashes), and `229` image prefix-cache bucket samples.

## Limitations

- **Equal 3-GPU cross-node TCP scope**: Measurements cover `Qwen/Qwen2.5-VL-7B-Instruct` on 4 ×
  L40S across two GPU `Node`s and one CPU `Node` over TCP; *RDMA* transfers, other models and
  other GPU families are unmeasured.
- **Unmeasured serving shapes**: Standalone *tokenize/prefill/decode (TPD)* (`Tokenize` +
  `Prefill` + `Decode`) and *tokenize/server (TS)* (`Tokenize` + `Server`) configurations are
  unmeasured.
- **Cold-cache `8k` `c=4` re-run**: The `8k` `c=4` *TEPD* cell was re-run cold after a client
  stream drop by deleting and recreating the *Prefill* `Pod`, so its **-60.2%** *TTFT* reduction
  is not directly comparable to warmed sequential cells.
- **Single-pass variance and attribution**: One pass per cell (8–24 requests) yields no confidence
  intervals and does not isolate KV-event hit rate from cross-node placement variance, cache state
  or run order.
- **Mixed-load regression and output caps**: Mixed Suite 2 combined output throughput fell **5.7%**
  on *TEPD* (`88.613` versus `93.949 tok/s`), and early stopping varied actual generated tokens
  across requests.

---

**See also** — [Disaggregated Tokenization](/gpustack-operator/v0.14.0-rc1/docs/modules/model-deployment/disaggregated-tokenization/index.md) (role, router and admission contract) ·
[Encode, Prefill and Decode Benchmark](/gpustack-operator/v0.14.0-rc1/docs/modules/model-deployment/encode-prefill-decode-benchmark/index.md) (H100 TCP and InfiniBand RDMA comparison) ·
[Prefill and Decode Benchmark](/gpustack-operator/v0.14.0-rc1/docs/modules/model-deployment/prefill-decode-benchmark/index.md) (equal-GPU text-model comparison)

**Next** → [Elastic EP](/gpustack-operator/v0.14.0-rc1/docs/modules/model-deployment/elastic-ep/index.md) — resize one serving instance's collective in place.
