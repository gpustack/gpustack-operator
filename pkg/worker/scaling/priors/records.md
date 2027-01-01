# Capacity prior provenance records

This file records provenance for `pkg/worker/scaling/priors/priors.yaml`. The catalog contains
only mode-keyed profiles with shared identity, stage or replica shapes, and `points[]`;
this ledger records upstream URLs, capture dates, SHA-256 checksums, import alignment rules, and
retirements or refusals. Do not commit upstream snapshots: keep `gen/priors/snapshots/` out of git
and put raw downloads in a temporary directory. Include a ledger entry with every catalog change.

## Alignment rules applied to accepted sources

The 2026-11-14 InferenceX sync was qualified under these rules:

- **Canonical model identity.** Every profile's `model` is the verified Hugging Face
  `<org>/<repo>` repository. Source-internal slugs (`dsr1`, `qwen3.5`, `llama70b`), ModelScope
  mirror orgs (`ZhipuAI/`, `MiniMax/`, `LLM-Research/`) and vendor-repackaged checkpoints
  (`amd/DeepSeek-R1-0528-MXFP4`, `nvidia/Llama-3.3-70B-Instruct-FP8`) adapt to the canonical
  repository before a profile is recorded; the repackaging shows up in the quantization token.
  The slug `minimaxm2.5` maps to `MiniMaxAI/MiniMax-M2.5`.
- **Aggregated mode.** Accept `disagg: false` with `prefill_num_workers <= 1`. Require at most
  2% error between system throughput and per-GPU throughput times GPU count. Rates are per replica.
  Multi-node shapes, including 16, 32 and 64 GPUs, are allowed.
- **Disaggregated mode.** Accept `disagg: true` only with positive stage worker counts and
  integer GPUs per stage worker. Require at most 2% system throughput conservation error.
  Keep each sweep's worker cohort fixed. Divide both worker counts and system rates by their
  greatest common divisor to represent one minimal coupled unit.
- **Engine families.** Map `dynamo-vllm`, `llmd-vllm` and `vllm-disagg` to `vllm`; map
  `dynamo-sglang` and `mori-sglang` to `sglang`.
- **Per-token ITL normalization.** The InferenceX collector records gaps between streamed
  messages, which can bundle more than one token. Chunk-gap percentiles divide by the measured
  mean chunk-to-token ratio (`mean_itl`/`mean_tpot`), falling back to *TPOT* quantiles when
  *ITL* is absent, to become per-token milliseconds.
- **Quantile interpolation.** `P90`/`P99` bracketing quantiles interpolate linearly to the
  configured quantile before qualification.

## Active Sources

### 2027-01-01 — Refresh InferenceX snapshot digests without profile changes

This digest-only refresh supersedes the 2026-12-24 record, which is archived under the
`## Historical sources` section below. The staged preflight re-merged the refreshed snapshots
into the catalog and the merge changed no profile, so `pkg/worker/scaling/priors/priors.yaml`
is untouched and still holds all 385 profiles: 205 aggregated and 180 disaggregated. No shape
was retired and no new shape qualified, so the retirement log gained no entry on this date.
Eleven of the twelve benchmark snapshots changed their SHA-256, while
`Llama-3.3-70B-Instruct-FP8` kept its digest
(`fa8adf10066cc73ffc9fd111259ab31d8ba2c05336aa3878dc520cb07c98a093`); every row count and
every per-dataset profile count is unchanged. Counts below were read from the staged preflight
report captured on 2027-01-01, which pins the upstream InferenceX repository at commit
`0b0222eb6accfaf7e370995d40d515cd5e4dc43b`.
The benchmark URLs use `https://inferencex.semianalysis.com/api/v1/benchmarks?model=<query ID>`.
The downloaded availability file from https://inferencex.semianalysis.com/api/v1/availability has
SHA-256 `95defe850c4df93dc793ebeb0b6cb9c43b88c83764a869091326c69611dabe01`, replacing the digest
recorded in the archived 2026-12-24 entry.

The refreshed availability snapshot also lists the slugs `dsv41flash`, `ergo`, `glm5.3flash`,
`glm5.4`, `kimik3.1`, `minimaxm31flash`, `minimaxm4` and `musespark`; `glm5.4` and `minimaxm4`
are newly listed since the archived 2026-12-24 entry. None of them carries a verified canonical
Hugging Face repository, so none was imported and no mapping was guessed; see the refusal table
below.

| Query ID | Rows | Aggregated | Disaggregated | SHA-256 |
|---|---:|---:|---:|---|
| `DeepSeek-R1-0528` | 1333 | 16 | 50 | `bdd0b00e0333a15dba040cc2456889f475115ae6eeb0d6fbd95ec9baee706d2f` |
| `DeepSeek-V4-Pro` | 935 | 18 | 11 | `4f94344d425079479ac46ed62407855de7958bdb83717c48d34e60c4dbb84182` |
| `GLM-5` | 512 | 10 | 12 | `1c0f947bd045e79e6529ce9d71a6bfc8cdac97975e0c7db48caa40c56dfbc5b6` |
| `GLM-5.2` | 200 | 0 | 0 | `ee0762ffd43712518c2e25a10fea52274edd13645d0cfef216f17754178fdebd` |
| `gpt-oss-120b` | 439 | 22 | 0 | `b0d4bcdeaedd62a563199dfe3c39d9110a12fdfe50b8215ff618def33110a314` |
| `Kimi-K2.5` | 381 | 18 | 10 | `a0b824398a8bf4d5cd87abecb452abfcb88409f1966b03f72111727da29a1bb8` |
| `Kimi-K3` | 114 | 1 | 0 | `8e6bdfae39f3ff581ba236266ec5f8fd45d0d188a3f3bcddc1a92c58e8a47b6d` |
| `Llama-3.3-70B-Instruct-FP8` | 681 | 31 | 0 | `fa8adf10066cc73ffc9fd111259ab31d8ba2c05336aa3878dc520cb07c98a093` |
| `MiniMax-M2.5` | 704 | 35 | 65 | `89919d393460d2409fac3ea323fcb976b2fc5130933eebd51d4ca71cdb01a033` |
| `MiniMax-M3` | 1247 | 32 | 22 | `951558a6207d72211a456cb5b456071f998f9f30a7240f9e76b5a6a72c40628b` |
| `Qwen-3.5-397B-A17B` | 1060 | 22 | 10 | `ae3df63baa00f25239cdfecc3cfadcfcf5b6b8093f64cb1e65dbb693313f8304` |
| `Qwen3.8-Flash-Next` | 156 | 0 | 0 | `4311c66f0aa9c61d7e82be1c9f32db8ad4cd682cbd62cc1a2542188d69276c68` |

As in the archived captures, the two zero-profile datasets (`GLM-5.2` and `Qwen3.8-Flash-Next`)
again qualified no shape in either mode.
Checksums were computed from the downloaded JSON files with `shasum -a 256`.

## Historical sources

### InferenceX, captured 2026-12-24 (superseded by the 2027-01-01 digest refresh)

This record was the active source table until the 2027-01-01 digest refresh above replaced its
snapshot digests without changing any profile. The text and table are archived as recorded.

#### 2026-12-24 — Refresh InferenceX snapshot digests without profile changes

This digest-only refresh supersedes the 2026-11-22 record, which is archived under the
`## Historical sources` section below. The staged preflight re-merged the refreshed snapshots
into the catalog and the merge changed no profile, so `pkg/worker/scaling/priors/priors.yaml`
is untouched and still holds all 385 profiles: 205 aggregated and 180 disaggregated. No shape
was retired and no new shape qualified, so the retirement log gained no entry on this date.
All twelve benchmark snapshots changed their SHA-256. Three of them also changed row counts:
`GLM-5.2` grew from 163 to 200 rows, `Qwen-3.5-397B-A17B` grew from 1051 to 1060 rows and
`Qwen3.8-Flash-Next` grew from 86 to 156 rows, while every other row count and every
per-dataset profile count is unchanged. Counts below were read from the staged preflight report
captured on 2026-12-24, which pins the upstream InferenceX repository at commit
`f6c3a7a6ae2584037d034b72091926a90b8ce451`.
The benchmark URLs use `https://inferencex.semianalysis.com/api/v1/benchmarks?model=<query ID>`.
The downloaded availability file from https://inferencex.semianalysis.com/api/v1/availability has
SHA-256 `8d261cd6dcc4814ccd180d1d180f1a8be25dd4a2856a7bcb8ddcde95e89f8214`, replacing the digest
recorded in the archived 2026-11-22 entry.

The refreshed availability snapshot also lists the slugs `dsv41flash`, `ergo`, `glm5.3flash`,
`kimik3.1`, `minimaxm31flash` and `musespark`. None of them carries a verified canonical Hugging
Face repository, so none was imported and no mapping was guessed; see the refusal table below.

| Query ID | Rows | Aggregated | Disaggregated | SHA-256 |
|---|---:|---:|---:|---|
| `DeepSeek-R1-0528` | 1333 | 16 | 50 | `a7561dd69b1bc267b61b6694a1d3bd2c91e5a84bd8d89966412fdd250bf009af` |
| `DeepSeek-V4-Pro` | 935 | 18 | 11 | `7ecd461204920b865658e2d2ba69c1f810c2d98d8b6331ecacb81709bf93a399` |
| `GLM-5` | 512 | 10 | 12 | `86b0d9d1e7b99199076ba903eaddc53ed2a0723c6f4bbf92d3e9b8ef70cb0509` |
| `GLM-5.2` | 200 | 0 | 0 | `7e047b28f55cb337e09ae4e31db9008f76faf59dadf6b0702b40c0a3f12440be` |
| `gpt-oss-120b` | 439 | 22 | 0 | `128584efa208d38a2eb03037c9857d2e6a09bfe96eee0282b61399779d7a5352` |
| `Kimi-K2.5` | 381 | 18 | 10 | `9a8d55205a1fd7160020574310a87c2593679139151f4ffcb7c77ee26a48ccde` |
| `Kimi-K3` | 114 | 1 | 0 | `b201b71cee62eebf51b22add15552eb1c4e88c81992e346c04db1c245eb31107` |
| `Llama-3.3-70B-Instruct-FP8` | 681 | 31 | 0 | `fa8adf10066cc73ffc9fd111259ab31d8ba2c05336aa3878dc520cb07c98a093` |
| `MiniMax-M2.5` | 704 | 35 | 65 | `fc202c40829f2366ae8f06138ec53defe081a4e97a841313a3761206230ccae1` |
| `MiniMax-M3` | 1247 | 32 | 22 | `77566a61ccebb9899792fb72d1b005b9a98b6fcfd07d877fd7654d962bc349e3` |
| `Qwen-3.5-397B-A17B` | 1060 | 22 | 10 | `766c580abadbe2dc60b88b92dc05ca8de02583af7eadf09830c3d406db540e8c` |
| `Qwen3.8-Flash-Next` | 156 | 0 | 0 | `b27eae764e08448536de22d1c1afe31c2e4212c4823d3c851a8f92eba0e83096` |

As in the archived captures, the two zero-profile datasets (`GLM-5.2` and `Qwen3.8-Flash-Next`)
again qualified no shape in either mode.
Checksums were computed from the downloaded JSON files with `shasum -a 256`.

### InferenceX, captured 2026-11-22 (superseded by the 2026-12-24 digest refresh)

This record was the active source table until the 2026-12-24 digest refresh above replaced its
snapshot digests without changing any profile. The text and table are archived as recorded.

#### 2026-11-22 — Refresh InferenceX snapshot digests without profile changes

This digest-only refresh superseded the 2026-11-19 record below. The staged preflight re-merged
the refreshed snapshots into the catalog and the merge changed no profile, so
`pkg/worker/scaling/priors/priors.yaml` held all 385 profiles: 205 aggregated and 180
disaggregated. No shape was retired and no new shape qualified, so the retirement log gained no
entry on that date.
Two benchmark snapshots changed their SHA-256 (`Qwen-3.5-397B-A17B` and `Qwen3.8-Flash-Next`):
`Qwen-3.5-397B-A17B` grew from 1034 to 1051 rows and `Qwen3.8-Flash-Next` grew from 77 to 86
rows, while both kept their per-dataset profile counts (22 aggregated and 10 disaggregated for
`Qwen-3.5-397B-A17B`, none for `Qwen3.8-Flash-Next`); every other row count and every
per-dataset profile count is unchanged. Counts below were read from the staged preflight report
captured on 2026-11-22.
The benchmark URLs use `https://inferencex.semianalysis.com/api/v1/benchmarks?model=<query ID>`.
The downloaded availability file from https://inferencex.semianalysis.com/api/v1/availability has
SHA-256 `ff5fde329e1616eb88abd6494f6f7451a50337d85d5d9175bd76d3dc0525129f`, replacing the digest
recorded in the archived 2026-11-19 entry.

The refreshed availability snapshot also lists the slugs `dsv41flash`, `glm5.3flash`, `kimik3.1`,
`minimaxm31flash` and `musespark`. None of them carries a verified canonical Hugging Face
repository, so none was imported and no mapping was guessed; see the refusal table below.

| Query ID | Rows | Aggregated | Disaggregated | SHA-256 |
|---|---:|---:|---:|---|
| `DeepSeek-R1-0528` | 1333 | 16 | 50 | `00aa63c54f0dcb71d8b3427891c74f669c800e73671f9639374f91f2127e655f` |
| `DeepSeek-V4-Pro` | 935 | 18 | 11 | `fc71ff287c04c319c5029e99c1f34c0aabf55826e473cfbed586c1a4858c7299` |
| `GLM-5` | 512 | 10 | 12 | `b19824dbb7a0fa07b731a99adf8e11638c2cc578bf76ee0bcbb8f23cecbfa4c3` |
| `GLM-5.2` | 163 | 0 | 0 | `f3149c8091739ea5b71804d6015419da2b7f439f18ad536eef71314534d7f3ef` |
| `gpt-oss-120b` | 439 | 22 | 0 | `52f3415e51a8be80ebf8e93673a444d967f1382090e41849fcb92ea26bcb7d95` |
| `Kimi-K2.5` | 381 | 18 | 10 | `f39d8be9d7c7ce81eb4ad04ec513b9a23cb995ac17735394a0bcf32d9775d6a4` |
| `Kimi-K3` | 114 | 1 | 0 | `855ffc967496da61ba888931e10d6797b8e79bff9f7d329253b9a10c37abc31a` |
| `Llama-3.3-70B-Instruct-FP8` | 681 | 31 | 0 | `d2ce48fdbd84936994d68bb28413f0e842da3b01a2c7a0958e4041699dc19792` |
| `MiniMax-M2.5` | 704 | 35 | 65 | `2d24657c2e27b03bf1d80c6ce8d4ea32296f7510e3b17f7ebbb576e3b509d85c` |
| `MiniMax-M3` | 1247 | 32 | 22 | `ad08a27315cfd6f6c57ce4047e5b977f43ba58a489d6550badf206c8534ad096` |
| `Qwen-3.5-397B-A17B` | 1051 | 22 | 10 | `a244cbc5eccdaf250bf2fc2b353a2bf24253cf0d2fe922c26131d943522107aa` |
| `Qwen3.8-Flash-Next` | 86 | 0 | 0 | `63f09abd7e47e3b49281be800b4ef6cb6d45c0c51e6eaf278d7a3f217c77510c` |

All rows in the two zero-profile datasets used speculative decoding or unsupported engines.
Checksums were computed from the downloaded JSON files with `shasum -a 256`.

### InferenceX, captured 2026-11-19 (superseded by the 2026-11-22 digest refresh)

This record was the active source table until the 2026-11-22 digest refresh above replaced its
snapshot digests without changing any profile. The text and table are archived as recorded.

#### 2026-11-19 — Refresh InferenceX snapshot digests without profile changes

This digest-only refresh superseded the 2026-11-14 record below. The staged preflight re-merged
the refreshed snapshots into the catalog and the merge changed no profile, so
`pkg/worker/scaling/priors/priors.yaml` held all 385 profiles: 205 aggregated and 180
disaggregated. No shape was retired and no new shape qualified, so the retirement log gained no
entry on that date. Four snapshots changed their SHA-256 (`DeepSeek-V4-Pro`, `GLM-5.2`,
`MiniMax-M3` and `Qwen-3.5-397B-A17B`), and `GLM-5.2` grew from 154 to 163 rows; every other
row count and every per-dataset profile count was unchanged. Counts below were read from the
staged preflight report captured on 2026-11-19.
The benchmark URLs use `https://inferencex.semianalysis.com/api/v1/benchmarks?model=<query ID>`.
The downloaded availability file from https://inferencex.semianalysis.com/api/v1/availability has
SHA-256 `77a0706ff087420d56728cd351dc2baae70bcd4643ea20b9cd6b082b36f5a786`, replacing the digest
recorded in the archived 2026-11-14 entry.

| Query ID | Rows | Aggregated | Disaggregated | SHA-256 |
|---|---:|---:|---:|---|
| `DeepSeek-R1-0528` | 1333 | 16 | 50 | `00aa63c54f0dcb71d8b3427891c74f669c800e73671f9639374f91f2127e655f` |
| `DeepSeek-V4-Pro` | 935 | 18 | 11 | `fc71ff287c04c319c5029e99c1f34c0aabf55826e473cfbed586c1a4858c7299` |
| `GLM-5` | 512 | 10 | 12 | `b19824dbb7a0fa07b731a99adf8e11638c2cc578bf76ee0bcbb8f23cecbfa4c3` |
| `GLM-5.2` | 163 | 0 | 0 | `f3149c8091739ea5b71804d6015419da2b7f439f18ad536eef71314534d7f3ef` |
| `gpt-oss-120b` | 439 | 22 | 0 | `52f3415e51a8be80ebf8e93673a444d967f1382090e41849fcb92ea26bcb7d95` |
| `Kimi-K2.5` | 381 | 18 | 10 | `f39d8be9d7c7ce81eb4ad04ec513b9a23cb995ac17735394a0bcf32d9775d6a4` |
| `Kimi-K3` | 114 | 1 | 0 | `855ffc967496da61ba888931e10d6797b8e79bff9f7d329253b9a10c37abc31a` |
| `Llama-3.3-70B-Instruct-FP8` | 681 | 31 | 0 | `d2ce48fdbd84936994d68bb28413f0e842da3b01a2c7a0958e4041699dc19792` |
| `MiniMax-M2.5` | 704 | 35 | 65 | `2d24657c2e27b03bf1d80c6ce8d4ea32296f7510e3b17f7ebbb576e3b509d85c` |
| `MiniMax-M3` | 1247 | 32 | 22 | `ad08a27315cfd6f6c57ce4047e5b977f43ba58a489d6550badf206c8534ad096` |
| `Qwen-3.5-397B-A17B` | 1034 | 22 | 10 | `c0bf361bb2af3f08a1ba839c123724826ea3af75d8c3f73a268c04dd456f77f5` |
| `Qwen3.8-Flash-Next` | 77 | 0 | 0 | `30c7befeb0cb61adf6c7aa53ba81ba09a7ee402d3b55c3d10477ec0457d10a2c` |

All rows in the two zero-profile datasets used speculative decoding or unsupported engines.
Checksums were computed from the downloaded JSON files with `shasum -a 256`.

### InferenceX, captured 2026-11-14 (superseded by the 2026-11-19 digest refresh)

This record was the active source table until the 2026-11-19 digest refresh above replaced its
snapshot digests without changing any profile. The text and table are archived as recorded.

#### 2026-11-14 — Sync InferenceX aggregated and disaggregated benchmarks

This sync supersedes the 2026-10-27 record below. It retired one previously published shape:
`aggregated / deepseek-ai/DeepSeek-V4-Pro / fp4 / sglang / nvidia-b300` with
`gpusPerReplica=4, tensorParallel=4, expertParallel=1`. See the [retirement log](#retirement-log).
It added 244 shapes: 64 aggregated and 180 disaggregated. The resulting catalog has 385 profiles:
205 aggregated and 180 disaggregated. Counts below were read from the catalog.
The benchmark URLs use `https://inferencex.semianalysis.com/api/v1/benchmarks?model=<query ID>`.
The downloaded availability file from https://inferencex.semianalysis.com/api/v1/availability has
SHA-256 `43bc03ac251697770697addc3e1c2b1ff64e78e444f2ed689fec6ed73d35ef23`.

| Query ID | Rows | Aggregated | Disaggregated | SHA-256 |
|---|---:|---:|---:|---|
| `DeepSeek-R1-0528` | 1333 | 16 | 50 | `00aa63c54f0dcb71d8b3427891c74f669c800e73671f9639374f91f2127e655f` |
| `DeepSeek-V4-Pro` | 935 | 18 | 11 | `c59dbd3c1cc7a10632b7eb1207f4619ed31527ac8e106490e1a367cf08026d40` |
| `GLM-5` | 512 | 10 | 12 | `b19824dbb7a0fa07b731a99adf8e11638c2cc578bf76ee0bcbb8f23cecbfa4c3` |
| `GLM-5.2` | 154 | 0 | 0 | `381da55b7b68b5734b2f87cdee45764ddf7a08f03cff16817f1c478c3e192bde` |
| `gpt-oss-120b` | 439 | 22 | 0 | `52f3415e51a8be80ebf8e93673a444d967f1382090e41849fcb92ea26bcb7d95` |
| `Kimi-K2.5` | 381 | 18 | 10 | `f39d8be9d7c7ce81eb4ad04ec513b9a23cb995ac17735394a0bcf32d9775d6a4` |
| `Kimi-K3` | 114 | 1 | 0 | `855ffc967496da61ba888931e10d6797b8e79bff9f7d329253b9a10c37abc31a` |
| `Llama-3.3-70B-Instruct-FP8` | 681 | 31 | 0 | `d2ce48fdbd84936994d68bb28413f0e842da3b01a2c7a0958e4041699dc19792` |
| `MiniMax-M2.5` | 704 | 35 | 65 | `2d24657c2e27b03bf1d80c6ce8d4ea32296f7510e3b17f7ebbb576e3b509d85c` |
| `MiniMax-M3` | 1247 | 32 | 22 | `72b3cb6446398b5c4698679b28778a39d671774d040806607c2a6d8469466197` |
| `Qwen-3.5-397B-A17B` | 1034 | 22 | 10 | `a449e9529e7996eda73f867c0de1f4fa112e27985678595e487eeefe9fbaeff5` |
| `Qwen3.8-Flash-Next` | 77 | 0 | 0 | `30c7befeb0cb61adf6c7aa53ba81ba09a7ee402d3b55c3d10477ec0457d10a2c` |

All rows in the two zero-profile datasets used speculative decoding or unsupported engines.
Checksums were computed from the downloaded JSON files with `shasum -a 256`.

### InferenceX, captured 2026-10-27 (superseded by the 2026-11-14 sync)

These eleven upstream datasets are licensed under `Apache-2.0`. Their source URLs follow the
pattern `https://inferencex.semianalysis.com/api/v1/benchmarks?model=<query id>` and appear below.

| Upstream query ID | Canonical Hugging Face model | Rows | SHA-256 |
|---|---|---:|---|
| `DeepSeek-R1-0528` | `deepseek-ai/DeepSeek-R1-0528` | 1310 | `2b5429b85cfaf18fcf4d3ddda7a86dd9668fe565620c5afcaeb8377a9c591382` |
| `Qwen-3.5-397B-A17B` | `Qwen/Qwen3.5-397B-A17B` | 1038 | `0fbe4e56509404b3327f088d82cda782df5b6c5415829be94087452ae4a351af` |
| `DeepSeek-V4-Pro` | `deepseek-ai/DeepSeek-V4-Pro` | 934 | `3940b220207a3d2c345b333cf277ed807b1e7d9498e98ab828a9cdef6bc05b4d` |
| `MiniMax-M3` | `MiniMaxAI/MiniMax-M3` | 1245 | `fb4da7c9119438d9ab6afaea50c8a0c0cd11b131d097663060540bfd24294f10` |
| `Llama-3.3-70B-Instruct-FP8` | `meta-llama/Llama-3.3-70B-Instruct` | 681 | `d6ece93ac335193d44d6b5f8fa54339ad9c129a00ccbb25b2604330a5335de86` |
| `gpt-oss-120b` | `openai/gpt-oss-120b` | 429 | `19b429e814fe77641e83d9d03c32f44ada4f5951a9023f3cbcfa040658cf2b34` |
| `Kimi-K2.5` | `moonshotai/Kimi-K2.5` | 372 | `519e6ea065597e26ee238f7b8986fd466dad8383967d2e090fe1e6f393965c60` |
| `GLM-5.2` | `zai-org/GLM-5.2` | 125 | `fbf6cf9d7f25af65cb51adc1cd2861ad92f74b684a22e43e0ac8fafa19189339` |
| `Kimi-K3` | `moonshotai/Kimi-K3` | 114 | `fda81e4cca855a80570b3043d316d44385352a2bbd0afea9dcb01bd0a44863e3` |
| `GLM-5` | `zai-org/GLM-5` | 512 | `2145eaeea02edb566fa4067fd25c4fd01f583895af2a4098944adc0267772865` |
| `Qwen3.8-Flash-Next` | `Qwen/Qwen3.8-Flash-Next` | 35 | `5845755fcca1fc7b1d05c7fb5423ef7f67e590fab6ac65833c6f8b6c040c900a` |

Source URLs and capture dates, per row:

| Upstream query ID | Source URL | Captured | License |
|---|---|---|---|
| `DeepSeek-R1-0528` | https://inferencex.semianalysis.com/api/v1/benchmarks?model=DeepSeek-R1-0528 | 2026-10-27 | Apache-2.0 |
| `Qwen-3.5-397B-A17B` | https://inferencex.semianalysis.com/api/v1/benchmarks?model=Qwen-3.5-397B-A17B | 2026-10-27 | Apache-2.0 |
| `DeepSeek-V4-Pro` | https://inferencex.semianalysis.com/api/v1/benchmarks?model=DeepSeek-V4-Pro | 2026-10-27 | Apache-2.0 |
| `MiniMax-M3` | https://inferencex.semianalysis.com/api/v1/benchmarks?model=MiniMax-M3 | 2026-10-27 | Apache-2.0 |
| `Llama-3.3-70B-Instruct-FP8` | https://inferencex.semianalysis.com/api/v1/benchmarks?model=Llama-3.3-70B-Instruct-FP8 | 2026-10-27 | Apache-2.0 |
| `gpt-oss-120b` | https://inferencex.semianalysis.com/api/v1/benchmarks?model=gpt-oss-120b | 2026-10-27 | Apache-2.0 |
| `Kimi-K2.5` | https://inferencex.semianalysis.com/api/v1/benchmarks?model=Kimi-K2.5 | 2026-10-27 | Apache-2.0 |
| `GLM-5.2` | https://inferencex.semianalysis.com/api/v1/benchmarks?model=GLM-5.2 | 2026-10-27 | Apache-2.0 |
| `Kimi-K3` | https://inferencex.semianalysis.com/api/v1/benchmarks?model=Kimi-K3 | 2026-10-27 | Apache-2.0 |
| `GLM-5` | https://inferencex.semianalysis.com/api/v1/benchmarks?model=GLM-5 | 2026-10-27 | Apache-2.0 |
| `Qwen3.8-Flash-Next` | https://inferencex.semianalysis.com/api/v1/benchmarks?model=Qwen3.8-Flash-Next | 2026-10-27 | Apache-2.0 |

## Refused and excluded sources

| Source | Evidence | Refusal reason |
|---|---|---|
| MLPerf Inference v6.1 single-QPS Server runs (inspected NVIDIA B300x8 DeepSeek-R1 run) | Publishes TTFT and TPOT P95, no direct ITL, no same-config multi-load boundary | Offline Server throughput has no equivalent interactive SLO; TPOT constraints do not establish an ITL quantile. No eligible capacity profile. |
| NVIDIA `nv_inference_benchmark.json` (519 rows, snapshot SHA-256 `af85101e389e5b7b479c10ed2d1b3660d268dc31d031895b2bceaf5e89219351`) | No P95/P99 TTFT or ITL, no image, revision, source URL or cache-missed count fields | Missing required latency quantiles and provenance; summaries must not be converted into fabricated P95 observations. |
| ROCm ATOM dashboard (inspected Qwen3.5-397B FP8, 4x MI355X, TP4 run) | `measurement_valid: false`, precision `null`, inter-token metric measured over collector chunk gaps, engine unsupported by this operator, artifacts expire in 15 days | Unsupported engine and unverifiable measurement validity; vendor results cannot seed another vendor's capacity without lineage. |
| InferenceX availability slugs `dsv41flash`, `ergo`, `glm5.3flash`, `glm5.4`, `kimik3.1`, `minimaxm31flash`, `minimaxm4`, `musespark` (2027-01-01 availability snapshot) | Slugs listed by the availability endpoint with no canonical mapping among the staged benchmark queries or catalog models | No verified Hugging Face repository; identity is never guessed, so these entries stay unimported. |

Refusals are evidence about the inspected snapshot or run, not blanket exclusions of the
source; any future import must pin the actual data snapshot and pass the same qualification.

## Retirement log

Use `go run ./gen/priors --retire` to remove profiles from `priors.yaml`. Select them by
`--mode`, `--model`, `--quantization`, `--engine`, `--hardware` or `--tp` / `--ep` / `--gpus`.
All selectors use the same identity rules. This table records those retirements and shapes
removed because they are absent from a full upstream refresh.

| Date | Removed | Reason |
|---|---|---|
| 2026-11-14 | `aggregated / deepseek-ai/DeepSeek-V4-Pro / fp4 / sglang / nvidia-b300` (`gpus=4, tp=4, ep=1`) | The refreshed `DeepSeek-V4-Pro` snapshot (SHA-256 `c59dbd3c1cc7a10632b7eb1207f4619ed31527ac8e106490e1a367cf08026d40`) no longer contains a qualifying 4-GPU `TP=4, EP=1` sweep for this configuration. It retains the `gpus=64, tp=8, ep=8` sweep. |
