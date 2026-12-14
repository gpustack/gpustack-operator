# Spec: Upgrade ModelTransfer HIXL to CANN 9.3 and Converge Ascend A5 Host RoCE onto `/host`

Status: Shipped
Type: Feature

- **Related Specs**: [2026-11-17-modular-loopwright-auto-sync.md](2026-11-17-modular-loopwright-auto-sync.md) · [2026-11-19-model-deployment-ascend-a5-comm-res.md](2026-11-19-model-deployment-ascend-a5-comm-res.md) · [2026-11-20-ascend-a5-kvcache-modeltransfer-and-dram-normalization.md](2026-11-20-ascend-a5-kvcache-modeltransfer-and-dram-normalization.md)

## Summary

Upgrade the Ascend `model-transfer` container image, Python SDK, and `.auto-sync` gates from CANN 9.2 / HIXL `v9.2.0` to the CANN 9.3 HIXL line, adopting the build-time symbol-pairing gate and offline auto-sync guard introduced in `gpustack/runner` commit [`51564af2ad9326d2a2a04d387ba7bd21f5026588`](https://github.com/gpustack/runner/commit/51564af2ad9326d2a2a04d387ba7bd21f5026588).
In the same change, remove mandatory `hostPath: /etc/hixlep (type: Directory)` mounts across `ModelTransfer`, `ModelDeployment`, and `KVCacheBackend`, and converge all three Ascend A5 Host RoCE (`roce:host`) paths onto read-only `/host` inspection.
Nodes without `/etc/hixlep` now run CANN 9.3 Host RoCE `LocalCommRes` auto-generation automatically, while nodes with static `/etc/hixlep` endpoint files (such as third-party CX7 NICs or older HDKs) keep using them with no manual override.

## Motivation

Four operational and ABI gaps block the Ascend CANN 9.3 transition today:

1. **Cross-minor HIXL mismatch between `gpustack/runner` and `pack/model-transfer/Dockerfile`**:
   - `gpustack/runner` commit [`51564af2ad9326d2a2a04d387ba7bd21f5026588`](https://github.com/gpustack/runner/commit/51564af2ad9326d2a2a04d387ba7bd21f5026588) moved `VLLM_HIXL_COMMIT` onto the `cann/hixl` `9.3.0` branch (`cf8617188bbcc48e5eeca27572ea27bb80622da4`, 2026-11-28, mirrored at `github.com/hicann/hixl`), dropped the `002`/`003` ACL rename patches (merged upstream in `cann/hixl` commit `2384c335`), and added a build-time `HIXL_DATADIST_MISMATCH` symbol-pairing check plus an offline `.auto-sync` gate.
   - [pack/model-transfer/Dockerfile](../pack/model-transfer/Dockerfile) still pins `CANN_RUNTIME_IMAGE="quay.io/ascend/cann:9.2.0-950-ubuntu22.04-py3.12"` and `HIXL_COMMIT="60dbe9d1d7d9a7eef04bc3dbf84edbad2188230a"` (`v9.2.0`), with no symbol-pairing gate after replacing `libcann_hixl.so`.
   - [.auto-sync/checks/validate_kv_transfer.sh](../.auto-sync/checks/validate_kv_transfer.sh) requires `HIXL_COMMIT` to match `gpustack/runner`'s `VLLM_HIXL_COMMIT`, which now crosses CANN minor versions (`9.3` commit onto a `9.2` base image) without a CANN-minor guard or a pairing-gate check.

2. **`HixlSourceBackend` requires CANN 9.3 `MemDesc.local_only`**:
   - [model-transfer/python/gpustack_model_transfer/source/backend.py](../model-transfer/python/gpustack_model_transfer/source/backend.py) fails closed with `SourceLocalOnlyRefusedError` when `hixl.MemDesc` lacks a writable `local_only` attribute.
   - In upstream [`cann/hixl`](https://gitcode.com/cann/hixl), `MemDesc.local_only` landed in commit `49bd2a25` on the `9.3.0*` branches only; it does not exist on `9.2.0`.
   - Today's CANN image smoke check in [pack/model-transfer/Dockerfile](../pack/model-transfer/Dockerfile) calls `RealHixlAPI()._require()`, which does not verify `MemDesc.local_only`. An image lacking `local_only` passes build checks and fails later on the first source registration.

3. **Transient `RESOURCE_EXHAUSTED` triggers unnecessary source quarantine**:
   - In upstream [`cann/hixl`](https://gitcode.com/cann/hixl) `9.3.0` (commit `459a01a8`), `transfer_async` returns `hixl.RESOURCE_EXHAUSTED` (`203900`) when transfer slots are exhausted without submitting hardware work or latching channel errors.
   - [model-transfer/python/gpustack_model_transfer/source/backend.py](../model-transfer/python/gpustack_model_transfer/source/backend.py) currently treats every non-`SUCCESS` return from `transfer_async` as an ambiguous post (`SourceUnavailableError` + `_uncertain_operations` quarantine).

4. **Mandatory `hostPath: /etc/hixlep (type: Directory)` blocks CANN 9.3 Host RoCE auto-generation across all three A5 components**:
   - In upstream [`cann/hixl`](https://gitcode.com/cann/hixl) `9.3.0` (`cf861718`, `host_roce_endpoint_generator.cc`) and the [HIXL wiki](https://gitcode.com/cann/hixl/wiki), `roce:host` supports in-memory `LocalCommRes` auto-generation via DCMI on Ascend A5 Server/PoD nodes with Huawei 1825 NICs (firmware `>= SP560 1.0.1.1.B031`) and HDK `>= 26.2.RC1.B082` using only `ASCEND_GLOBAL_RESOURCE_CONFIG='{"comm_resource_config.protocol_desc":["roce:host"]}'`.
   - Third-party NICs (such as CX7), older HDKs, and 650/standard cards still require static endpoint files (`/etc/hixlep/ub_endpoint_npu_<phy_id>.json`) or `comm_resource_config.nic_topo_path`.
   - Currently, [daemonset.yaml](../deploy/gpustack-operator/chart/templates/model-transfer/daemonset.yaml), [vllm.go](../pkg/worker/kvcache/inject/vllm.go), [model_deployment_render.go](../pkg/worker/controllers/worker/model_deployment_render.go), and [member_workload.go](../pkg/worker/kvcache/mooncake/member_workload.go) all declare a mandatory `hostPath: /etc/hixlep (type: Directory)` volume and hardcode `/etc/hixlep` in rendered config. On CANN 9.3 nodes without `/etc/hixlep`, kubelet refuses to start all three Pods before container code runs.

### Goals

- Target users: Ascend A5 (`950PR`/`950DT`) cluster administrators, `gpustack-operator` release engineers operating `.auto-sync`, and workload owners running remote weight delivery, disaggregated serving, or Mooncake KV cache pools over Ascend Host RoCE.
- Upgrade `pack/model-transfer/Dockerfile` and `hack/package.sh` to the CANN 9.3 line (`quay.io/ascend/cann:9.3.0-beta.2-950-ubuntu22.04-py3.12`, default `CANN_VERSION=9.3`, `HIXL_COMMIT` aligned with `gpustack/runner` `cf861718`, keeping `001_channel_generation.patch`), ready to switch to CANN `9.3.0` GA with a one-line base-image update.
- Enforce build-time symbol pairing in `pack/model-transfer/Dockerfile` (`libllm_datadist.so` and Python `hixl` native `.so` undefined `4hixl` symbols against the installed `libcann_hixl.so`, plus a `MemDesc.local_only` check).
- Enforce offline `.auto-sync` (`kv-transfer-sync`) gates that lock the Dockerfile symbol-pairing check, require CANN-minor alignment between `CANN_RUNTIME_IMAGE` and `gpustack/runner`'s `CANN_VERSION`, emit `cann9.3-a5` Stage A build recommendations, and keep all `.auto-sync/digests/*.lock.json` lockfiles valid.
- Align `gpustack_model_transfer` (`model-transfer/python`) with HIXL 9.3: validate `MemDesc.local_only` in `RealHixlAPI`, update provenance to `cf861718`, treat `hixl.RESOURCE_EXHAUSTED` as a clean pre-post `SourcePrePostError`, and probe `/host/etc/hixlep` then `/etc/hixlep` safely under `roce:host` with fallback to CANN 9.3 auto-generation when absent.
- Converge Host RoCE `/etc/hixlep` detection across `device-manager`, `ModelTransfer`, `ModelDeployment`, and `KVCacheBackend` onto read-only `/host` inspection, removing all mandatory `hostPath: /etc/hixlep (type: Directory)` mounts without mutating host `/etc` or granting `/host` access to tenant engine Pods.
- Update [docs/reference/ascend-a5-matrix.md](../docs/reference/ascend-a5-matrix.md), chart docs, and all affected module guides and diagrams to reflect the CANN 9.3 HIXL and `/host` Host RoCE contract.

### Non-Goals

- Stage B tag promotion of unpublished `gpustack/model-transfer:*-cann9.3-a5` image tags into `deploy/gpustack-operator/chart/values.yaml` or `pkg/worker/settings/value.go` before multi-arch images are published on Docker Hub.
- Upgrading `pack/mirrored-mooncake/Dockerfile`'s default `CANN_BUILDER_IMAGE` / `CANN_RUNTIME_IMAGE` (`9.1.1-910b`) to CANN 9.3 (Mooncake CANN 9.3 image builds stay separate dispatch/recipe work).
- Adding new CRD fields to `ModelDeployment` or `KVCacheBackend`, adding new operator-wide `Setting`s for `KVCacheBackend` host-root mounting, or changing `instance-host-path-volume-allowed` from its `false` default.
- Provisioning `/etc/hixlep/ub_endpoint_npu_*.json` or `nic_topo.json` files on host nodes.
- Enabling `roce_config.hixl_backend: true` (native verbs Host RoCE) by default; users opt in via `ASCEND_GLOBAL_RESOURCE_CONFIG` passthrough when both endpoints support it.

## Proposal

Adopt the `gpustack/runner` `51564af` HIXL upgrade and symbol-pairing gate pattern in `pack/model-transfer/Dockerfile` and `.auto-sync`, align the `gpustack_model_transfer` Python SDK with HIXL 9.3 contracts, and unify Ascend A5 Host RoCE endpoint discovery across `device-manager`, `ModelTransfer`, `ModelDeployment`, and `KVCacheBackend` around read-only `/host` inspection.

Every component follows one deterministic rule for Host RoCE (`roce:host`):

1. If the user explicitly declares `ASCEND_LOCAL_COMM_RES`, `local_comm_res_path`, `comm_resource_config.nic_topo_path` (flat or nested), or an overriding `/etc/hixlep` volume, honor the explicit declaration and fail closed if an explicit directory resolution is invalid.
2. Otherwise, inspect the host's `/etc/hixlep` read-only through `/host` (never through `hostPath: /etc/hixlep type: Directory` and never via `DirectoryOrCreate`).
3. If `/etc/hixlep` exists on the host as a real non-symlink directory, provide it read-only and resolve the NPU's `ub_endpoint_npu_<phy_id>.json` (or `ub_endpoint_npu_0.json` for Mooncake members); fail closed if the directory exists but the expected regular file is missing or symlinked.
4. If `/etc/hixlep` does not exist on the host (or `/host` inspection is disabled), omit `local_comm_res_path` / `ascend_local_comm_res_path` and run CANN 9.3 `roce:host` auto-generation (`{"comm_resource_config.protocol_desc":["roce:host"]}`).

### User Stories

#### Story 1
As a GPUStack Operator maintainer, I want `pack/model-transfer/Dockerfile` to build the CANN `model-transfer` image on the CANN 9.3 HIXL line and fail the Docker build if the rebuilt `libcann_hixl.so` misses any `hixl` symbol required by the base image's native consumers (`libllm_datadist.so` and the Python `hixl` extension), so that ABI drift cannot ship into published `model-transfer` images.

#### Story 2
As an Ascend cluster operator running remote model weight delivery, I want the `model-transfer` CANN image to ship a paired CANN 9.3 `hixl` host library and Python binding exposing `MemDesc.local_only` (verified at image build time), so that `HixlSourceBackend` registers source blocks as `local_only` without failing at startup or running with mismatched host and Python libraries.

#### Story 3
As a release engineer maintaining `.auto-sync` (`kv-transfer-sync`), I want `validate_kv_transfer.sh`, `preflight-kv-transfer.sh`, `base_image_builds.py`, and `instructions/kv-transfer.md` to enforce both `gpustack/runner` HIXL parity and the presence of the Dockerfile symbol-pairing gate (plus CANN-minor alignment), so that automated sync PRs cannot drop the gate or pair a CANN 9.3 `HIXL_COMMIT` onto a CANN 9.2 base image.

#### Story 4
As an Ascend A5 operator deploying remote model weight delivery on CANN 9.3, I want `gpustack_model_transfer` to validate `MemDesc.local_only` on runtime import, treat HIXL 9.3 `RESOURCE_EXHAUSTED` (`203900`) as a clean pre-post refusal rather than quarantining the source, and detect `/host/etc/hixlep` or `/etc/hixlep` safely with automatic fallback to CANN 9.3 `roce:host` auto-generation, so that source workers run reliably under concurrency and start cleanly with or without static `/etc/hixlep` files.

#### Story 5
As an Ascend A5 cluster administrator operating `ModelTransfer`, `ModelDeployment`, and `KVCacheBackend` over Host RoCE, I want all three workloads to converge on read-only `/host` detection for `/etc/hixlep` instead of mandatory `hostPath: /etc/hixlep (type: Directory)` mounts (with `device-manager` conditionally mounting `/etc/hixlep` into `ModelDeployment` Pods so tenant engines never mount `/host`), so that CANN 9.3 nodes with Huawei 1825 NICs run without static host files while CX7 and older-HDK nodes carrying `/etc/hixlep` continue to work automatically.

### Core Features & Acceptance Criteria

1. **CANN 9.3 `model-transfer` Packaging & Build-Time Symbol-Pairing Gate**
   - [pack/model-transfer/Dockerfile](../pack/model-transfer/Dockerfile) sets `CANN_RUNTIME_IMAGE="quay.io/ascend/cann:9.3.0-beta.2-950-ubuntu22.04-py3.12"` and `HIXL_COMMIT` to `cf8617188bbcc48e5eeca27572ea27bb80622da4` (or the paired `9.3.0` commit that clears the build-time symbol-pairing gate against `9.3.0-beta.2`, documented with the pairing check output).
   - [hack/package.sh](../hack/package.sh) defaults `CANN_VERSION` to `9.3` (producing `-cann9.3-a5` tags).
   - [pack/model-transfer/patches/hixl/001_channel_generation.patch](../pack/model-transfer/patches/hixl/001_channel_generation.patch) applies cleanly with `patch --batch --fuzz=0 -p1`; no `002`/`003` ACL rename patches are added.
   - The symbol-pairing gate runs with `nm -D` (in `hixl-host-builder` where `build-essential` provides `nm`, or in `cann` if `nm` is present in the base image) and checks:
     1. Every undefined `4hixl` symbol in `${ASCEND_HOME_PATH}`'s `libllm_datadist.so` (when present) is defined by the rebuilt `libcann_hixl.so`, failing with `HIXL_DATADIST_MISMATCH` otherwise.
     2. Every undefined `4hixl` symbol in the installed Python `hixl` native extension (`hixl*.so`) is defined by the rebuilt `libcann_hixl.so`, failing with `HIXL_PYTHON_MISMATCH` otherwise.
   - The `cann` stage smoke check verifies `RealHixlAPI()._require()` AND verifies `hixl.MemDesc(0, 0).local_only` is readable and writable as a boolean.

2. **`.auto-sync` (`kv-transfer-sync`) Offline Pairing & CANN-Minor Gates**
   - [.auto-sync/checks/validate_kv_transfer.sh](../.auto-sync/checks/validate_kv_transfer.sh) fails if `pack/model-transfer/Dockerfile` carries `HIXL_COMMIT` without the build-time symbol-pairing gate markers (`libllm_datadist`, `HIXL_DATADIST_MISMATCH`, and `HIXL_PYTHON_MISMATCH`).
   - [.auto-sync/checks/validate_kv_transfer.sh](../.auto-sync/checks/validate_kv_transfer.sh) and [.auto-sync/scripts/preflight-kv-transfer.sh](../.auto-sync/scripts/preflight-kv-transfer.sh) verify that the CANN minor version parsed from `CANN_RUNTIME_IMAGE` in `pack/model-transfer/Dockerfile` matches `gpustack/runner`'s `CANN_VERSION` (normalized to `X.Y`, optional read when absent in minimal fixtures) before enforcing `HIXL_COMMIT == VLLM_HIXL_COMMIT`; a cross-minor mismatch fails explicitly rather than pairing a newer-minor commit onto an older-minor base image.
   - [.auto-sync/checks/base_image_builds.py](../.auto-sync/checks/base_image_builds.py) derives the recommended Stage A `model-transfer` `cann` tag suffix from `CANN_RUNTIME_IMAGE`'s CANN minor (`cann9.3-a5`) when it advances past the published default in `values.yaml`.
   - [.auto-sync/instructions/kv-transfer.md](../.auto-sync/instructions/kv-transfer.md) documents the pairing gate and CANN-minor alignment rule; all 6 `.auto-sync/digests/*.lock.json` lockfiles and `.auto-sync/proposals/kv-transfer.json` are refreshed to stay consistent with `autosync-selftest.sh`.
   - Self-tests in `hack/check/autosync-selftest.sh` cover the pairing gate (present vs individually dropped markers), CANN-minor mismatch refusal, and `base_image_builds.py` `cann9.3-a5` tag derivation.

3. **`gpustack_model_transfer` Python SDK HIXL 9.3 Alignment**
   - `RealHixlAPI._check_surface()` in [runtime.py](../model-transfer/python/gpustack_model_transfer/backends/hixl/runtime.py) instantiates `hixl.MemDesc(0, 0)` and verifies `local_only` is readable and writable as a boolean (raising `VersionMismatchError` on pre-9.3 bindings while staying compatible with plain-class fakes). `PINNED_COMMIT` provenance updates to `cf8617188bbcc48e5eeca27572ea27bb80622da4`.
   - `HixlSourceBackend._post_write()` in [backend.py](../model-transfer/python/gpustack_model_transfer/source/backend.py) checks for `RESOURCE_EXHAUSTED` (`getattr(hixl, "RESOURCE_EXHAUSTED", None)`):
     - When `owner is None` (`cached is None`), calls `self._disconnect_peer(endpoint)` (propagating fail-closed `_uncertain_connections` if disconnect fails), removes `endpoint` from `self._peers`, releases the file reference, stamps `"submit"` on the error, logs the `"submit"` stage, and raises `SourcePrePostError`.
     - When `owner is not None` (`cached is not None`), decrements `cached["active"]`, removes `endpoint` from `self._peers`, releases the file reference, stamps `"submit"`, logs `"submit"`, and raises `SourcePrePostError` without recording `_uncertain_operations` or quarantining the generation (retaining the idle cached connection for session reuse/teardown).
     - All other non-`SUCCESS` statuses retain the existing unknown-outcome quarantine behavior.
   - `build_hixl_init_options()` in [runtime.py](../model-transfer/python/gpustack_model_transfer/backends/hixl/runtime.py):
     - Preserves explicit `ASCEND_LOCAL_COMM_RES`, explicit file `local_comm_res_path` verbatim, and explicit `comm_resource_config.nic_topo_path` (checking both flat dotted `"comm_resource_config.nic_topo_path"` and nested `comm_resource_config["nic_topo_path"]`), failing closed on invalid explicit directory resolution.
     - When `ASCEND_LOCAL_COMM_RES` is empty, neither `local_comm_res_path` nor `nic_topo_path` (flat or nested) is set, and `protocol_desc` selects `roce:host`, probes `/host/etc/hixlep` first and `/etc/hixlep` second:
       - Skips absent paths and rejects symlinks safely without traversing host symlinks into the container root.
       - If a real non-symlink directory is found, resolves the active ACL physical NPU ID to `<dir>/ub_endpoint_npu_<phy_id>.json` and sets `local_comm_res_path` (failing closed with `SourceUnavailableError` if the directory exists but the NPU's regular non-symlink file is missing or symlinked).
       - If neither directory exists, leaves `local_comm_res_path` unset so CANN 9.3 runs `roce:host` auto-generation.
   - `hixl_init_options_need_acl_context()` returns `True` whenever `build_hixl_init_options()` will resolve an NPU endpoint file from either an explicit directory `local_comm_res_path` or a detected `/host/etc/hixlep` / `/etc/hixlep` directory (and `False` when explicit `nic_topo_path` or `ASCEND_LOCAL_COMM_RES` suppresses probing).

4. **Unified `/host` Host-RoCE Convergence across `device-manager`, `ModelTransfer`, `ModelDeployment`, and `KVCacheBackend`**
   - **`device-manager` ([deviceplugin.go](../pkg/devicemanager/allocator/ascend/deviceplugin.go))**:
     - `appendAscend950HostMounts()` inspects `/etc/hixlep` via `s.hostFS.Lstat("/etc/hixlep")` (reusing `deviceManager.hostRootMount.enabled` and `pkg/utils/hostfs.ReadOnlyHostFS`).
     - Uses path-component overlap detection (equal, ancestor, or descendant) across both `ctr.VolumeMounts` and `resp.Mounts` so `/etc` or `/etc/hixlep/ub_endpoint_npu_0.json` mounts yield cleanly without colliding or shadowing.
     - If `/etc/hixlep` is a real non-symlink directory and no mount overlaps `/etc/hixlep`, `Allocate` appends `{HostPath: "/etc/hixlep", ContainerPath: "/etc/hixlep", ReadOnly: true}`.
     - If absent, symlinked, non-directory, or `hostRootMount.enabled=false`, `Allocate` logs and skips without failing allocation.
     - Non-A5 Ascend families (`910`, `910B`, `910C`, `310P`, `310B`) receive no `/etc/hixlep` mount.
   - **`ModelTransfer` Chart ([daemonset.yaml](../deploy/gpustack-operator/chart/templates/model-transfer/daemonset.yaml), [values.yaml](../deploy/gpustack-operator/chart/values.yaml))**:
     - Removes the mandatory `hostPath: /etc/hixlep (type: Directory)` volume from `gpustack-operator-model-transfer-ascend`.
     - Adds `modelTransfer.hostRootMount.enabled` (boolean, default `true`, mirroring `deviceManager.hostRootMount.enabled`, read directly without Sprig `default true` so explicit `false` is honored).
     - When `modelTransfer.ascend.hostRoCE.enabled=true` and `modelTransfer.hostRootMount.enabled=true`, mounts host `/` read-only at `/host` on the `worker` container ONLY (never on `broker` or `stage-libs`). Includes `hostRootMount` in `model-transfer.gpustack.ai/config-hash`.
     - Defaults `ASCEND_GLOBAL_RESOURCE_CONFIG` to `{"comm_resource_config.protocol_desc":["roce:host"]}` on the `worker` container when `modelTransfer.env` does not declare it.
   - **`ModelDeployment` ([vllm.go](../pkg/worker/kvcache/inject/vllm.go), [model_deployment_render.go](../pkg/worker/controllers/worker/model_deployment_render.go), [model_deployment_transfer.go](../pkg/worker/controllers/worker/model_deployment_transfer.go), [model_deployment_connector.go](../pkg/worker/controllers/worker/model_deployment_connector.go))**:
     - Removes all mandatory `hostPath: /etc/hixlep (type: Directory)` volumes from `ModelDeployment` Pod specs (both KV connector and remote weight delivery). Tenant engine Pods NEVER mount `/host`; they receive `/etc/hixlep` conditionally from `device-manager` at `Allocate` time (or from explicit user `additionalVolumes`).
     - For A5 Host RoCE remote weight delivery (`applyModelTransfer`), defaults `ASCEND_GLOBAL_RESOURCE_CONFIG` to `{"comm_resource_config.protocol_desc":["roce:host"]}` (when unset in user env). Inside the container, `gpustack_model_transfer` detects `/etc/hixlep` vs absent.
     - For A5 Host RoCE `vLLM` KV connectors (`vllm.go` + `model_deployment_render.go`):
       - Defaults `ASCEND_GLOBAL_RESOURCE_CONFIG` to `{"comm_resource_config.protocol_desc":["roce:host"]}` when unset in user role env.
       - Wraps `mainC.Command` as `["sh", "-c", script, "sh", <origCmd...>]` BEFORE `applyModelTransfer` / `staging.applyToContainer` so engine flags remain separate tokens in `mainC.Command` (preserving `scanModelDeploymentParallelism` and `c.Args` passthrough).
       - Inside the wrapper: if the user explicitly set `ASCEND_LOCAL_COMM_RES`, `local_comm_res_path`, or `nic_topo_path` (flat or nested), or if `/etc/hixlep` is absent or symlinked, run `exec "$@"` directly in POSIX `sh` with zero Python overhead. Only when `/etc/hixlep` is a real non-symlink directory and no explicit override applies, rewrite the outer `--kv-transfer-config` with `GPUSTACK_ENGINE_SENTINEL_ENABLE=0 python3 -S` to inject `"ascend_local_comm_res_path":"/etc/hixlep"` (never touching inner `MultiConnector` children), then `exec "$@"`.
   - **`KVCacheBackend` Mooncake ([member_workload.go](../pkg/worker/kvcache/mooncake/member_workload.go), [kv_cache_backend.go](../pkg/worker/webhooks/worker/kv_cache_backend.go))**:
     - Removes the mandatory `hostPath: /etc/hixlep (type: Directory)` volume from CANN Host RoCE member DaemonSets (`protocol: CANN`, `fabricInterfaceCount >= 1`), keeping exported `PathsOverlap` and `AscendHIXLEPPath` intact.
     - Mounts host `/etc` read-only at `/host/etc` on the member container (limiting exposure so host root trees such as `/var/lib/kubelet/pki` stay unmounted; yielding if user `hostPaths` or `localDisks` overlaps `/host/etc` or `/etc/hixlep`; updating the admission webhook `localDisks[].path` overlap guard to reject `/host/etc` overlap on CANN Host RoCE groups, and updating the doc comment in `api/worker/v1alpha1/kv_cache_backend.go` + generated outputs).
     - Keeps defaulting `ASCEND_LOCAL_COMM_RES=""` in `renderMemberEnv` when absent from `extraEnv`.
     - When `extraEnv` does not declare `ASCEND_GLOBAL_RESOURCE_CONFIG`, sets `Command` to `["sh", "-c", script, "sh"]` (trailing `"sh"` as `$0` so `Args` such as `--port` and `-D` are preserved into `exec mc_store_rest_server "$@"`):
       - If `${ASCEND_LOCAL_COMM_RES:-}` is non-empty (explicit user `ASCEND_LOCAL_COMM_RES`), skips `/etc/hixlep` probing and exports `ASCEND_GLOBAL_RESOURCE_CONFIG='{"comm_resource_config.protocol_desc":["roce:host"]}'` without overwriting `ASCEND_LOCAL_COMM_RES`.
       - Otherwise probes `/etc/hixlep` (if user-mounted via `hostPaths`) then `/host/etc/hixlep` (non-symlink directory check):
         - If the directory exists and `ub_endpoint_npu_0.json` is a non-symlink regular file, exports `ASCEND_GLOBAL_RESOURCE_CONFIG='{"comm_resource_config.protocol_desc":["roce:host"],"local_comm_res_path":"<resolved_file>"}'`.
         - If the directory exists but `ub_endpoint_npu_0.json` is missing or symlinked, fails closed with an actionable stderr error.
         - If the directory is absent, exports `ASCEND_GLOBAL_RESOURCE_CONFIG='{"comm_resource_config.protocol_desc":["roce:host"]}'` (CANN 9.3 auto-generation).

### Notes / Constraints / Caveats

- **Upgrade compatibility**: Per user direction, backward compatibility with old hardcoded `/etc/hixlep` Pod specs and render hashes on Ascend A5 Host RoCE is not a constraint. Golden render fixtures and unit tests update to the converged `/host` design. Non-A5 Ascend (`910B`, `910C`) and non-Ascend workloads remain unaffected (`modelDeploymentRenderVersion` stays `7`, and frozen `legacy-render` fixtures remain untouched).
- **`KVCacheBackend` host-etc policy (resolved)**: CANN Host RoCE members mount host `/etc` read-only at `/host/etc` (excluding `/var/lib/kubelet/pki` and `/root`) without adding a new CRD field or global `Setting`, yielding whenever user `hostPaths` (or `localDisks`) overlaps `/host/etc` or `/etc/hixlep`.
- **Stage A vs Stage B publication boundary**: Updating `pack/model-transfer/Dockerfile` and `hack/package.sh` is Stage A. Default image tags in `deploy/gpustack-operator/chart/values.yaml`, `values.schema.json`, `README.md`, and `pkg/worker/settings/value.go` remain untouched until multi-arch `gpustack/model-transfer:*-cann9.3-a5` images are published on Docker Hub.
- **CANN 9.3.0 GA transition**: `quay.io/ascend/cann:9.3.0-beta.2-950-ubuntu22.04-py3.12` (published 2026-12-09) is the latest published CANN 9.3.0 base image at spec time; no `9.3.0-950-ubuntu22.04-py3.12` GA tag exists yet. Moving to GA later is a one-line `CANN_RUNTIME_IMAGE` update gated by the same symbol-pairing check.
- **CANN 9.3 Host RoCE auto-generation hardware prerequisites**: Upstream `cann/hixl` `9.3.0` (`cf861718`, verified on `github.com/hicann/hixl`) auto-generates `roce:host` endpoints via DCMI only on A5 Server/PoD nodes with Huawei 1825 NICs (`>= SP560 1.0.1.1.B031`) and HDK `>= 26.2.RC1.B082`. CX7 third-party NICs, older HDKs, and 650/standard cards continue to work by placing `/etc/hixlep/ub_endpoint_npu_*.json` on the host (detected automatically via `/host`) or by setting `comm_resource_config.nic_topo_path` in `ASCEND_GLOBAL_RESOURCE_CONFIG`.
- **Chart schema, codegen & docs regeneration**: Changes to `values.yaml` regenerate `values.schema.json` and `README.md`; doc comment updates in `api/worker/v1alpha1/kv_cache_backend.go` run `make generate`; all docs updates pass `make lint docs`.
- **Documentation updates**: Update [docs/reference/ascend-a5-matrix.md](../docs/reference/ascend-a5-matrix.md), [docs/getting-started/vendor-prerequisites.md](../docs/getting-started/vendor-prerequisites.md), [docs/modules/kv-cache/local-disk-tier.md](../docs/modules/kv-cache/local-disk-tier.md), [docs/reference/model-deployment-parameters.md](../docs/reference/model-deployment-parameters.md), [docs/modules/model-delivery/remote.md](../docs/modules/model-delivery/remote.md), [docs/modules/kv-cache/backend.md](../docs/modules/kv-cache/backend.md), [docs/modules/model-deployment/prefill-decode.md](../docs/modules/model-deployment/prefill-decode.md), and `docs/assets/diagrams/model-deployment-transfer-decision.svg`.

### Boundaries

- **Always:**
  - Keep `pack/model-transfer/patches/hixl/001_channel_generation.patch` byte-identical to `gpustack/runner` `pack/cann/patches/hixl/001_channel_generation.patch` and applied with `--fuzz=0`.
  - Run `nm -D` symbol-pairing checks against both `libllm_datadist.so` (when present) and the Python `hixl` native extension `.so` in `pack/model-transfer/Dockerfile`.
  - Reject symlinks when inspecting `/host/etc/hixlep`, `/etc/hixlep`, and leaf `ub_endpoint_npu_*.json` files so container code never follows absolute host symlinks into the container root.
  - Preserve `exec "$@"` (with trailing `"sh"` as `$0` when `Args` exist) in every startup wrapper for `ModelDeployment` and `KVCacheBackend`, and keep `GPUSTACK_ENGINE_SENTINEL_ENABLE=0 python3 -S` on any wrapper Python invocation.
  - Regenerate all 6 `.auto-sync/digests/*.lock.json` lockfiles whenever `.auto-sync/checks/**` changes.
  - Run all relevant lint targets (`make lint`, `make lint python`, `make lint chart`, `make lint docs`) and unit test suites (`go test`, `uv run pytest`, `autosync-selftest.sh`).
- **Ask first:**
  - If the Docker build of `quay.io/ascend/cann:9.3.0-beta.2-950-ubuntu22.04-py3.12` fails the `HIXL_DATADIST_MISMATCH` gate against `cf861718` (because `9.3.0-beta.2` predates `241737fe`'s TLS refactor), ask before pinning a different `HIXL_COMMIT` or switching base image rather than bypassing the gate.
  - Before dispatching `gh workflow run "Base Image"` or promoting published image tags into `values.yaml` / `settings`.
- **Never:**
  - Never bypass or weaken `HIXL_DATADIST_MISMATCH` / `HIXL_PYTHON_MISMATCH`.
  - Never mount `/` (`/host`) into tenant `ModelDeployment` engine Pods, `model-transfer` `broker`, or `stage-libs` containers.
  - Never use `hostPath.type: DirectoryOrCreate` for `/etc/hixlep`.
  - Never reference unpublished `gpustack/model-transfer:*-cann9.3-a5` tags in `deploy/gpustack-operator/chart/values.yaml` or `pkg/worker/settings/value.go`.
  - Never silently swallow a missing `ub_endpoint_npu_<phy_id>.json` when `/etc/hixlep` exists on the host or overwrite an explicit `ASCEND_LOCAL_COMM_RES` / `local_comm_res_path` / `nic_topo_path`.

### Risks and Mitigations

- **`9.3.0-beta.2` base image `libllm_datadist.so` predates `cf861718` TLS refactor (`TlsCertWatcher` vs `WipeTlsKey`)** → `T0` PoC runs the `HIXL_DATADIST_MISMATCH` gate deterministically before `T1`; if triggered, pin the matching `9.3.0` commit or wait for a post-`241737fe` base image.
- **`nm` (`binutils`) absent in `CANN_RUNTIME_IMAGE` `cann` stage** → `T0` verifies `nm` availability; if absent in the runtime base image, run the `nm -D` gate inside `hixl-host-builder` (which already installs `build-essential` over the same `${CANN_RUNTIME_IMAGE}`) against `/out/hixl/libcann_hixl.so` plus the base image's `libllm_datadist.so` and Python `hixl*.so`.
- **Policy-restricted clusters disallow `hostPath: "/"` on `model-transfer` or `KVCacheBackend`** → Gate `model-transfer`'s `/host` mount behind `modelTransfer.hostRootMount.enabled` (default `true`, read without Sprig `default true`), and allow `KVCacheBackend` members to yield when user `hostPaths` (or `localDisks`) overlaps `/etc/hixlep` or `/host`. When `/host` is absent, workloads cleanly fall into CANN 9.3 auto-generation.
- **Composing `ModelDeployment` A5 Host RoCE KV wrapper with `modelTransferWrapCommand`, `engine-sentinel`, and drain parallelism scanners** → Wrap `mainC.Command` as `["sh", "-c", script, "sh", <origCmd...>]` before `applyModelTransfer` / `staging.applyToContainer`, keeping engine flags as separate tokens in `mainC.Command` and invoking `GPUSTACK_ENGINE_SENTINEL_ENABLE=0 python3 -S` only when rewriting JSON for a present `/etc/hixlep` with no user override.
- **Symlink escape when reading `/host/etc/hixlep` from Python or shell** → Use `pkg/utils/hostfs.ReadOnlyHostFS` (`os.OpenRoot`) in Go (`device-manager`), explicit `os.path.islink` / `O_NOFOLLOW` in Python, and `[ ! -L ... ]` in POSIX shell on both directory and leaf JSON file.
- **Non-session `HixlSourceBackend.post_write` leaking native connections on `RESOURCE_EXHAUSTED`** → Disconnect natively when `owner is None` (recording `_uncertain_connections` fail-closed on disconnect failure) and decrement `cached["active"]` without disconnecting when `owner is not None`.
- **`.auto-sync` lockfile drift when editing `.auto-sync/checks/**`** → Regenerate all 6 `.auto-sync/digests/*.lock.json` files in `T2` and verify with `bash hack/check/autosync-selftest.sh`.

## Design Details

### Commands

**Execution environment (confirmed):** Local workstation (`darwin/arm64` with local `go`, `uv`, `helm`, and `docker` daemon `29.9.2` + `buildx`). Unit tests, lint gates, chart render tests, auto-sync self-tests, and CANN Docker image symbol-pairing builds run locally; live multi-node Ascend A5 hardware E2E runs out-of-band after image publication.

```bash
# Go unit tests for affected packages
go test -race -cover ./pkg/devicemanager/allocator/ascend/... ./pkg/worker/kvcache/inject/... ./pkg/worker/kvcache/mooncake/... ./pkg/worker/webhooks/worker/...
go test -race ./pkg/worker/controllers/worker/... ./pkg/worker/kuberess/...

# Update ModelDeployment golden YAML fixtures after deliberate A5 Host RoCE render changes
go test ./pkg/worker/controllers/worker/... -run TestModelDeploymentGoldenYAML -update

# Python SDK lint and targeted / full unit tests
make -C model-transfer/python lint
cd model-transfer/python && uv run pytest -q tests/hixl/ tests/source/test_hixl_source_local_only.py tests/source/test_hixl_connection_reuse.py tests/source/test_hixl_alignment.py
make -C model-transfer/python test

# Regenerate API artifacts (when api/ comments change), auto-sync selftest, and repo lint gates
make generate
bash hack/check/autosync-selftest.sh
make lint
make lint python
make lint chart
make lint docs

# Build CANN 9.3 model-transfer image locally (requires Docker buildx)
PACKAGE_ARCH=arm64 PACKAGE_TAG=dev MODEL_TRANSFER_BUILD_FLAVOR=cann \
  make package model-transfer
```

### Project Structure

```text
pack/model-transfer/
  Dockerfile                                  # CANN 9.3 base image, HIXL_COMMIT, symbol-pairing & local_only gates
  patches/hixl/001_channel_generation.patch   # Peer-restart channel generation fix (runner parity)
hack/
  package.sh                                  # Default CANN_VERSION=9.3 for model-transfer cann flavor
  check/autosync-selftest.sh                  # Selftest coverage for HIXL pairing gate & CANN-minor guard
.auto-sync/
  checks/validate_kv_transfer.sh              # Offline symbol-pairing gate & CANN-minor alignment check
  checks/base_image_builds.py                 # Stage A cann9.3-a5 tag recommendation logic
  scripts/preflight-kv-transfer.sh            # Preflight CANN-minor alignment tracking
  instructions/kv-transfer.md                 # Auto-sync operator rules for HIXL pairing
  digests/*.lock.json                         # Lockfile digests pinned to .auto-sync/checks and kv-transfer files
  proposals/kv-transfer.json                  # Synced HIXL commit record
model-transfer/python/gpustack_model_transfer/
  backends/hixl/runtime.py                    # MemDesc.local_only surface check, /host/etc/hixlep probe & fallback
  source/backend.py                           # HIXL RESOURCE_EXHAUSTED pre-post handling (session & non-session)
pkg/devicemanager/allocator/ascend/
  deviceplugin.go                             # Conditional read-only /etc/hixlep mount via /host (overlap-safe)
pkg/worker/kvcache/inject/
  vllm.go                                     # Remove hard /etc/hixlep mount; A5 Host RoCE CANN 9.3 env
pkg/worker/controllers/worker/
  model_deployment_render.go                  # Remove hard /etc/hixlep mount; compose A5 Host RoCE KV startup wrapper
  model_deployment_transfer.go                # Default roce:host without hardcoded local_comm_res_path
  model_deployment_connector.go               # Update A5 Host RoCE connector fingerprint/binding metadata
  model_deployment_artifact.go                # Update Ascend A5 Host RoCE remote mount comment
pkg/worker/kvcache/mooncake/
  member_workload.go                          # Replace hard /etc/hixlep mount with read-only /host probe wrapper
pkg/worker/webhooks/worker/
  kv_cache_backend.go                         # Update localDisks path overlap guard for /host
api/worker/v1alpha1/
  kv_cache_backend.go                         # Update FabricInterfaceCount doc comment (+ make generate outputs)
deploy/gpustack-operator/chart/
  values.yaml                                 # Add modelTransfer.hostRootMount.enabled; update hostRoCE docs
  templates/model-transfer/daemonset.yaml     # Mount /host RO on worker only; drop hard /etc/hixlep mount
  ci/test-model-transfer.sh                   # Offline Helm render assertions for /host and hostRootMount toggle
docs/
  reference/ascend-a5-matrix.md               # Unified /host detection and CANN 9.3 Host RoCE matrix
  reference/model-deployment-parameters.md    # Updated A5 Host RoCE rendered flags and defaults
  getting-started/vendor-prerequisites.md     # Updated A5 /etc/hixlep optional prerequisite notes
  modules/kv-cache/local-disk-tier.md         # Updated /host overlap rule for CANN Host RoCE
  modules/kv-cache/backend.md                 # Updated A5 Host RoCE member behavior
  modules/model-delivery/remote.md            # Updated Ascend source /host Host RoCE notes
  modules/model-deployment/prefill-decode.md  # Updated A5 Host RoCE P/D notes
  assets/diagrams/model-deployment-transfer-decision.svg  # Updated A5 Host RoCE decision text
```

### Code Style

Representative Go style from [pkg/devicemanager/allocator/ascend/deviceplugin.go](../pkg/devicemanager/allocator/ascend/deviceplugin.go) (`appendAscend950HostMounts`):

```go
if !hasMountPath(ctr, resp, routeConfPath) {
	info, err := s.hostFS.Lstat(routeConfPath)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		s.Logger.V(4).Info("skipping ascend A5 host mount, file absent", "path", routeConfPath)
	case err != nil:
		s.Logger.V(2).Info("skipping ascend A5 host mount, file inspect failed",
			"path", routeConfPath, "error", err)
	case !info.Mode().IsRegular():
		s.Logger.V(2).Info("skipping ascend A5 host mount, path is not a regular file",
			"path", routeConfPath, "mode", info.Mode().Type().String())
	default:
		resp.Mounts = append(resp.Mounts, &deviceplugin.Mount{
			HostPath:      routeConfPath,
			ContainerPath: routeConfPath,
			ReadOnly:      true,
		})
	}
}
```

Key conventions:
- Go files use `snake_case`, explicit error handling, table-driven tests, and plain short comments with no emoji or task IDs.
- Python files under `model-transfer/python/` follow `ruff check` and `ruff format`, keep vendor imports lazy inside methods, and fail closed with typed errors.
- Chart changes regenerate `values.schema.json` and `README.md`, API comment edits run `make generate`, and docs updates pass `make lint docs`.

### Implementation Plan

> Dependency DAG: `T0 -> T1 -> T2` runs sequentially (PoC gates packaging, packaging gates `.auto-sync`); `T3`, `T4`, `T5`, `T6`, and `T7` have disjoint `Owns:` sets and can execute in parallel alongside `T0`–`T2`; `T8` is the final documentation and cross-component verification checkpoint.

- [x] **T0 · CANN 9.3 HIXL symbol-pairing PoC**
      Blocked by: None
      Owns: None (read-only spike; writes no repository files)
      Gate: review
      Acceptance: Empirically verify against `quay.io/ascend/cann:9.3.0-beta.2-950-ubuntu22.04-py3.12` and `github.com/hicann/hixl` commit `cf8617188bbcc48e5eeca27572ea27bb80622da4` (with `001_channel_generation.patch`) that: (1) `nm` availability in the runtime vs builder stage is confirmed, (2) `nm -D` `comm -23` finds zero missing `4hixl` symbols in both `libllm_datadist.so` and the Python `hixl*.so` extension against the rebuilt `libcann_hixl.so`, and (3) `hixl.MemDesc(0, 0).local_only` is readable and writable as a boolean. If `9.3.0-beta.2` fails symbol pairing with `cf861718`, stop and report the exact missing symbols to the user before proceeding to `T1`.
      Verify: Local `docker buildx` throwaway build or container inspection of `quay.io/ascend/cann:9.3.0-beta.2-950-ubuntu22.04-py3.12` exits 0 with zero `HIXL_DATADIST_MISMATCH` / `HIXL_PYTHON_MISMATCH` lines and `MemDesc.local_only` assertion passing.

- [x] **T1 · ModelTransfer CANN 9.3 Dockerfile and packaging update**
      Blocked by: T0
      Owns: `pack/model-transfer/Dockerfile`, `hack/package.sh`
      Gate: review
      Acceptance: `pack/model-transfer/Dockerfile` sets `CANN_RUNTIME_IMAGE="quay.io/ascend/cann:9.3.0-beta.2-950-ubuntu22.04-py3.12"`, sets `HIXL_COMMIT` to the `T0`-verified `9.3.0` pin (`cf8617188bbcc48e5eeca27572ea27bb80622da4`), retains `001_channel_generation.patch` (`--fuzz=0`), enforces build-time `HIXL_DATADIST_MISMATCH` (`libllm_datadist.so`) and `HIXL_PYTHON_MISMATCH` (`hixl*.so`) `nm -D` gates against `libcann_hixl.so` (running in `hixl-host-builder` if the runtime base lacks `nm`), and asserts `hixl.MemDesc(0, 0).local_only` readable/writable in the import smoke check. `hack/package.sh` defaults `CANN_VERSION` to `9.3`.
      Verify: `PACKAGE_ARCH=arm64 PACKAGE_TAG=dev MODEL_TRANSFER_BUILD_FLAVOR=cann make package model-transfer` exits 0 locally with both symbol-pairing gates and the `MemDesc.local_only` check passing.

- [x] **T2 · Auto-sync offline HIXL pairing, CANN-minor gates, and lockfiles**
      Blocked by: T1
      Owns: `.auto-sync/checks/validate_kv_transfer.sh`, `.auto-sync/checks/base_image_builds.py`, `.auto-sync/scripts/preflight-kv-transfer.sh`, `.auto-sync/instructions/kv-transfer.md`, `.auto-sync/digests/*.lock.json`, `.auto-sync/proposals/kv-transfer.json`, `hack/check/autosync-selftest.sh`
      Gate: review
      Acceptance: `validate_kv_transfer.sh` rejects any `pack/model-transfer/Dockerfile` carrying `HIXL_COMMIT` without `libllm_datadist`, `HIXL_DATADIST_MISMATCH`, and `HIXL_PYTHON_MISMATCH`; both `validate_kv_transfer.sh` and `preflight-kv-transfer.sh` check that the normalized `X.Y` CANN minor from `CANN_RUNTIME_IMAGE` matches `gpustack/runner`'s optional `CANN_VERSION` before enforcing `HIXL_COMMIT` parity; `base_image_builds.py` derives Stage A `cann9.3-a5` tag recommendations from `CANN_RUNTIME_IMAGE`'s CANN minor; `instructions/kv-transfer.md` documents both gates; all 6 `.auto-sync/digests/*.lock.json` lockfiles and `.auto-sync/proposals/kv-transfer.json` (`versions.hixl`) are updated; `autosync-selftest.sh` adds clean-up-registered throwaway tests covering dropped pairing markers, cross-minor mismatch refusal, and `cann9.3-a5` tag recommendation.
      Verify: `bash hack/check/autosync-selftest.sh` exits 0.

- [x] **T3 · Python SDK HIXL 9.3 alignment and `/host` probe**
      Blocked by: None
      Owns: `model-transfer/python/gpustack_model_transfer/backends/hixl/**`, `model-transfer/python/gpustack_model_transfer/source/backend.py`, `model-transfer/python/tests/hixl/**`, `model-transfer/python/tests/source/test_hixl_*.py`
      Gate: review
      Acceptance: `RealHixlAPI._check_surface()` instantiates `hixl.MemDesc(0, 0)` and verifies `local_only` is readable and writable as a boolean (raising `VersionMismatchError` when absent, compatible with plain-class fakes) and updates `PINNED_COMMIT` provenance to `cf8617188bbcc48e5eeca27572ea27bb80622da4`. `HixlSourceBackend._post_write()` treats `hixl.RESOURCE_EXHAUSTED` (`203900`, resolved via `getattr`) as pre-post `SourcePrePostError` stamped with stage `"submit"`: when `owner is None` (`cached is None`), disconnects natively via `_disconnect_peer` (failing closed into `_uncertain_connections` if disconnect fails) and unwinds `_peers` + file refcount; when `owner is not None`, decrements `cached["active"]` and unwinds `_peers` + file refcount without recording `_uncertain_operations`. `build_hixl_init_options()` preserves explicit file `local_comm_res_path` verbatim and checks both flat and nested `comm_resource_config.nic_topo_path`; when none of those or `ASCEND_LOCAL_COMM_RES` is set under `roce:host`, probes `/host/etc/hixlep` then `/etc/hixlep` (rejecting symlinks on dir and leaf file, failing closed if dir exists without valid `ub_endpoint_npu_<phy_id>.json`, and omitting `local_comm_res_path` for CANN 9.3 auto-gen when absent). `hixl_init_options_need_acl_context()` mirrors the same probe rule. Unit tests cover every branch.
      Verify: `make -C model-transfer/python lint && make -C model-transfer/python test` exits 0.

- [x] **T4 · `device-manager` Ascend A5 conditional `/etc/hixlep` mount via `/host`**
      Blocked by: None
      Owns: `pkg/devicemanager/allocator/ascend/**`
      Gate: review
      Acceptance: `appendAscend950HostMounts()` inspects `/etc/hixlep` via `s.hostFS.Lstat("/etc/hixlep")` and uses path-component overlap checking (equal, ancestor, or descendant) across both `ctr.VolumeMounts` and `resp.Mounts`. Appends `{HostPath: "/etc/hixlep", ContainerPath: "/etc/hixlep", ReadOnly: true}` only on Ascend `family == "950"` allocations when `/etc/hixlep` is a real non-symlink directory and does not overlap any existing mount. Absent, symlinked, non-directory, overlapping (`/etc`, `/etc/hixlep/ub_endpoint_npu_0.json`), `hostFS == nil`, and non-A5 cases skip cleanly without failing allocation. Table-driven unit tests cover every branch.
      Verify: `go test -race -cover ./pkg/devicemanager/allocator/ascend/...` exits 0.

- [x] **T5 · `ModelTransfer` Helm chart `/host` convergence**
      Blocked by: None
      Owns: `deploy/gpustack-operator/chart/values.yaml`, `deploy/gpustack-operator/chart/values.schema.json`, `deploy/gpustack-operator/chart/README.md.gotmpl`, `deploy/gpustack-operator/chart/README.md`, `deploy/gpustack-operator/chart/templates/model-transfer/daemonset.yaml`, `deploy/gpustack-operator/chart/ci/test-model-transfer.sh`, `pkg/worker/kuberess/chart_test.go`
      Gate: review
      Acceptance: Removes mandatory `hostPath: /etc/hixlep (type: Directory)` from `daemonset.yaml`; adds `modelTransfer.hostRootMount.enabled` (default `true`, evaluated directly without Sprig `default true` so explicit `false` works); mounts host `/` read-only at `/host` on the Ascend `worker` container ONLY when `ascend.hostRoCE.enabled=true` and `hostRootMount.enabled=true` (never on `broker`, `stage-libs`, `nvidia`, or `amd`) and includes `hostRootMount` in `model-transfer.gpustack.ai/config-hash`; defaults `ASCEND_GLOBAL_RESOURCE_CONFIG` to `{"comm_resource_config.protocol_desc":["roce:host"]}` without `local_comm_res_path`. Regenerates `values.schema.json` and `README.md`, and updates `test-model-transfer.sh` (including `hostRootMount.enabled=false`) and `chart_test.go`.
      Verify: `make lint chart && go test -race ./pkg/worker/kuberess/...` exits 0.

- [x] **T6 · `ModelDeployment` Ascend A5 Host RoCE `/host` convergence**
      Blocked by: None
      Owns: `pkg/worker/kvcache/inject/vllm.go`, `pkg/worker/kvcache/inject/ascend_a5_test.go`, `pkg/worker/controllers/worker/model_deployment_render.go`, `pkg/worker/controllers/worker/model_deployment_transfer.go`, `pkg/worker/controllers/worker/model_deployment_connector.go`, `pkg/worker/controllers/worker/model_deployment_artifact.go`, `pkg/worker/controllers/worker/model_deployment_render_test.go`, `pkg/worker/controllers/worker/model_deployment_transfer_test.go`, `pkg/worker/controllers/worker/model_deployment_connector_test.go`, `pkg/worker/controllers/worker/testdata/golden-render/**`
      Gate: review
      Acceptance: Removes mandatory `hostPath: /etc/hixlep (type: Directory)` volumes from `vllm.go` and `model_deployment_render.go` (tenant engine Pods never mount `/host`; user `additionalVolumes` at `/etc/hixlep` remain supported). Defaults `ASCEND_GLOBAL_RESOURCE_CONFIG='{"comm_resource_config.protocol_desc":["roce:host"]}'` for both A5 Host RoCE remote weight delivery (`applyModelTransfer`) and `vLLM` KV connectors (`vllm.go`) when unset in role env. Wraps `mainC.Command` as `["sh", "-c", script, "sh", <origCmd...>]` BEFORE `applyModelTransfer` / `staging.applyToContainer` (keeping engine flags as separate tokens in `mainC.Command` so `scanModelDeploymentParallelism` and `c.Args` passthrough stay intact). Wrapper executes `exec "$@"` directly in POSIX `sh` when `/etc/hixlep` is absent/symlinked or when user env sets `ASCEND_LOCAL_COMM_RES`, `local_comm_res_path`, or `nic_topo_path` (flat or nested); only when `/etc/hixlep` is a real non-symlink dir without explicit overrides, runs `GPUSTACK_ENGINE_SENTINEL_ENABLE=0 python3 -S` to inject `"ascend_local_comm_res_path":"/etc/hixlep"` into the outer `--kv-transfer-config` (never inner `MultiConnector` children) before `exec "$@"`. Updates unit tests, shell-execution tests, and golden YAML fixtures.
      Verify: `go test -race -cover ./pkg/worker/kvcache/inject/... && go test -race ./pkg/worker/controllers/worker/...` exits 0.

- [x] **T7 · `KVCacheBackend` Mooncake Ascend A5 Host RoCE `/host` convergence**
      Blocked by: None
      Owns: `pkg/worker/kvcache/mooncake/member_workload.go`, `pkg/worker/kvcache/mooncake/member_workload_test.go`, `pkg/worker/webhooks/worker/kv_cache_backend.go`, `pkg/worker/webhooks/worker/kv_cache_backend_test.go`, `api/worker/v1alpha1/kv_cache_backend.go`, `api/worker/v1alpha1/zz_generated.crds.go`, `api/worker/v1alpha1/generated.proto`, `api/worker/zz_generated.openapi.go`
      Gate: review
      Acceptance: Replaces mandatory `hostPath: /etc/hixlep (type: Directory)` in `member_workload.go` with read-only host `/` mounted at `/host` on CANN Host RoCE members (yielding if user `hostPaths` or `localDisks` overlaps `/host` or `/etc/hixlep`; retains exported `PathsOverlap` and `AscendHIXLEPPath`). Updates `kv_cache_backend.go` webhook to guard `localDisks[].path` against overlapping `/host` when mounted, and updates `api/worker/v1alpha1/kv_cache_backend.go` `FabricInterfaceCount` doc comment with `make generate`. Keeps defaulting `ASCEND_LOCAL_COMM_RES=""` in `renderMemberEnv` when absent from `extraEnv`. When `extraEnv` omits `ASCEND_GLOBAL_RESOURCE_CONFIG`, sets `Command` to `["sh", "-c", script, "sh"]` (preserving `Args` like `--port` / `-D` past `$0`): if `${ASCEND_LOCAL_COMM_RES:-}` is non-empty, skips probing and exports `{"comm_resource_config.protocol_desc":["roce:host"]}` without clobbering `ASCEND_LOCAL_COMM_RES`; otherwise probes `/etc/hixlep` then `/host/etc/hixlep` (rejecting symlinks on dir and `ub_endpoint_npu_0.json`, failing closed if dir exists without valid regular file, and exporting CANN 9.3 auto-gen config when absent) before `exec mc_store_rest_server "$@"`. Unit and shell-execution tests cover every branch.
      Verify: `go test -race -cover ./pkg/worker/kvcache/mooncake/... ./pkg/worker/webhooks/worker/...` exits 0.

- [x] **T8 · Documentation updates and full verification checkpoint**
      Blocked by: T1, T2, T3, T4, T5, T6, T7
      Owns: `docs/reference/ascend-a5-matrix.md`, `docs/reference/model-deployment-parameters.md`, `docs/getting-started/vendor-prerequisites.md`, `docs/modules/kv-cache/local-disk-tier.md`, `docs/modules/kv-cache/backend.md`, `docs/modules/model-delivery/remote.md`, `docs/modules/model-deployment/prefill-decode.md`, `docs/assets/diagrams/model-deployment-transfer-decision.svg`
      Acceptance: Updates all listed docs and diagrams to reflect CANN 9.3 HIXL, unified `/host` Host RoCE detection across `ModelTransfer`, `ModelDeployment`, and `KVCacheBackend`, `/host` `localDisks` overlap guard, and `modelTransfer.hostRootMount.enabled`. Re-verifies combined `pack/model-transfer` CANN build (with `T3` wheel) and all lint, codegen, and unit test gates.
      Verify: `make lint && make lint python && make lint chart && make lint docs && bash hack/check/autosync-selftest.sh` exits 0.

### Test Plan

[ ] I/we understand the owners of the involved components may require updates to existing tests to make this code solid enough prior to committing the changes necessary to implement this enhancement.

#### Prerequisite testing updates
- Update existing Ascend A5 Host RoCE assertions in `pkg/worker/kvcache/inject/ascend_a5_test.go`, `pkg/worker/controllers/worker/model_deployment_render_test.go`, `pkg/worker/controllers/worker/model_deployment_connector_test.go`, `pkg/worker/controllers/worker/model_deployment_transfer_test.go`, `pkg/worker/kvcache/mooncake/member_workload_test.go`, `pkg/worker/webhooks/worker/kv_cache_backend_test.go`, `deploy/gpustack-operator/chart/ci/test-model-transfer.sh`, and the three A5 Host RoCE golden YAML fixtures under `pkg/worker/controllers/worker/testdata/golden-render/` to assert the converged `/host` contract rather than mandatory `hostPath: /etc/hixlep (type: Directory)` mounts.

#### Unit tests
Baseline statement coverage measured on 2026-12-14 before implementation (targets preserve or raise coverage):
- `pkg/devicemanager/allocator/ascend`: `2026-12-14` - `91.2%` (add conditional `/etc/hixlep` non-symlink directory, absent, symlink, regular-file, overlap collisions across both `ctr.VolumeMounts` and `resp.Mounts` including `/etc`, `/etc/hixlep/ub_endpoint_npu_0.json`, `/etc/hixlep/`, non-colliding `/etc/hixlep2`, `hostFS == nil`, and non-A5 cases).
- `pkg/worker/kvcache/inject`: `2026-12-14` - `94.4%` (add A5 Host RoCE `roce:host` default env, absence of hard `/etc/hixlep` volume, and `MultiConnector` assertions).
- `pkg/worker/kvcache/mooncake`: `2026-12-14` - `93.4%` (add `/host` RO mount, user `hostPaths` and `localDisks` yield, explicit `ASCEND_LOCAL_COMM_RES` preservation, `$0` arg preservation with `group=1` `--port` and `-D`, and startup `/etc/hixlep` vs `/host/etc/hixlep` vs auto-gen shell-execution tests).
- `pkg/worker/webhooks/worker`: `2026-12-14` - `89.9%` (add `localDisks[].path` overlap check for `/host` on CANN Host RoCE members).
- `pkg/worker/controllers/worker`: `2026-12-14` - `golden + render suite` (cover combined `ModelDeployment` KV + `model-transfer` + `engine-sentinel` wrapper composition, `scanModelDeploymentParallelism` compatibility, explicit user env override suppression, user `additionalVolumes` preservation, and refreshed golden YAML fixtures).
- `model-transfer/python` (`tests/hixl/`, `tests/source/test_hixl_*.py`): `2026-12-14` - `205 passed in 5.36s` (add `RealHixlAPI` `MemDesc.local_only` surface checks; `RESOURCE_EXHAUSTED` pre-post refusal on both non-session `post_write` with `_disconnect_peer` + disconnect-failure fail-closed and session `post_session_write` retry + `close_session_connections`, verifying `gpustack_native_stage == "submit"`; symlinked `/host/etc/hixlep` skip, real dir with missing/symlinked leaf fail-closed, nested `comm_resource_config.nic_topo_path` probe suppression, and CANN 9.3 auto-gen fallback).
- `deploy/gpustack-operator/chart/ci/test-model-transfer.sh` & `hack/check/autosync-selftest.sh`: offline Helm template assertions (`modelTransfer.hostRootMount.enabled=true` and `false`, `config-hash` change, `broker`/`stage-libs`/`nvidia`/`amd` `/host` exclusion) and `.auto-sync` individual pairing-marker drop, CANN-minor mismatch refusal, and `base_image_builds.py` `cann9.3-a5` tag derivation self-tests.

#### Integration tests
- Local container build verification (`T0` / `T1` / `T8`): build `pack/model-transfer` `--target cann` against `quay.io/ascend/cann:9.3.0-beta.2-950-ubuntu22.04-py3.12` and verify `HIXL_DATADIST_MISMATCH`, `HIXL_PYTHON_MISMATCH`, `RealHixlAPI()._require()`, and `MemDesc(0, 0).local_only`.
- Shell startup wrapper execution tests (in Go `exec.Command("sh", ...)` tests): execute the exact rendered `ModelDeployment` and `KVCacheBackend` startup wrapper scripts against temporary root/endpoint trees covering present `/etc/hixlep`, absent `/etc/hixlep`, symlinked `/etc/hixlep`, missing/symlinked `ub_endpoint_npu_0.json`, explicit user env overrides, `MultiConnector` outer-only rewrite, `GPUSTACK_ENGINE_SENTINEL_ENABLE=1`, and non-empty `Args` (`--port 8081`, `--load-format model-transfer`).

#### e2e tests
- Hardware E2E on a multi-node Ascend A5 (`950PR`/`950DT`) cluster with CANN 9.3 engine images (`vllm-ascend:v0.34.0rc1-a5`) and `gpustack/model-transfer:*-cann9.3-a5` (covering both a Huawei 1825 + HDK `>= 26.2.RC1.B082` node without `/etc/hixlep` and a node carrying `/etc/hixlep/ub_endpoint_npu_*.json`) is deferred to live cluster qualification after `Base Image` publication, because this workstation has no Ascend NPU hardware.

## Alternatives

1. **Stay on CANN 9.2 base image and add only the symbol-pairing gate**:
   - Rejected because `HixlSourceBackend` already requires `MemDesc.local_only`, which only exists in `cann/hixl` `9.3.0*`, and `gpustack/runner` has already moved `VLLM_HIXL_COMMIT` onto CANN 9.3 (`cf861718`). Staying on 9.2 forces dual-track `.auto-sync` logic while leaving real Ascend source registration broken.
2. **Use `hostPath.type: DirectoryOrCreate` for `/etc/hixlep` across workloads**:
   - Rejected because kubelet creates an empty `/etc/hixlep` directory on every host node, mutating host `/etc` state and making an unprepared node indistinguishable from a misconfigured static-endpoint node.
3. **Add explicit Chart/CRD toggles (`localCommResMode: auto | hixlep`, `nicTopoPath`, or a global `KVCacheBackend` host-root `Setting`) instead of `/host` inspection**:
   - Rejected because a single DaemonSet or `ModelDeployment` spanning mixed nodes (Huawei 1825 nodes without `/etc/hixlep` and CX7/older-HDK nodes with `/etc/hixlep`) cannot vary static volume declarations per node, and adding a `KVCacheBackend` host-root `Setting` increases schema and reconciler maintenance cost when yielding on user `hostPaths` already covers overrides cleanly.
4. **Split `ModelDeployment` and `KVCacheBackend` `/host` convergence into a separate spec**:
   - Rejected because `ModelTransfer`, `ModelDeployment`, and `KVCacheBackend` run on the same Ascend A5 nodes and share the same Host RoCE `/etc/hixlep` assumption; converging all three together keeps the cluster contract consistent in one release.

## Open Questions

1. **Exact `9.3.0-beta.2` symbol pairing with `cf861718` (resolved by `T0`)**: Measured on `quay.io/ascend/cann:9.3.0-beta.2-950-ubuntu22.04-py3.12` (`linux/arm64`) with `github.com/hicann/hixl` `cf8617188bbcc48e5eeca27572ea27bb80622da4` + `001_channel_generation.patch` (`--fuzz=0`): `HIXL_DATADIST_MISMATCH=0` (`5/5` symbols matched), `HIXL_PYTHON_MISMATCH=0` (`19/19` symbols matched), and `hixl.MemDesc(0, 0).local_only` is a readable/writable `bool` (`RESOURCE_EXHAUSTED == 203900`).
