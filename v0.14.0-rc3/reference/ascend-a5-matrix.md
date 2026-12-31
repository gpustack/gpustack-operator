# Ascend A5 Matrix

Evidence: contract. Canonical host, device-plugin, serving, cache and remote-transfer matrix for
Ascend Atlas A5 (`AcceleratorType` *`status.detail.family`* `"950"`, `Ascend950PR` and
`Ascend950DT`). Ascend A2 and A3 (`family` other than `"950"`) retain legacy rendering unchanged.

## Contents

- [Host prerequisites](#host-prerequisites)
- [UB topology and RDMA](#ub-topology-and-rdma)
- [Conditional host mounts](#conditional-host-mounts)
- [ModelDeployment matrix](#modeldeployment-matrix)
- [KVCacheBackend matrix](#kvcachebackend-matrix)
- [Remote delivery matrix](#remote-delivery-matrix)

## Host prerequisites

Atlas A5 distinguishes on-die UnifiedBus (*UB*) / Unified Remote Memory Access (*URMA*) from Linux
Host RDMA (*Host RoCE*). Host preparation and `preflight` checks verify the runtime, ranktable and
endpoint files before workloads land on the node.

### Runtime and ranktable

- **Container runtime**: Install `ascend-docker-runtime` newer than `26.0.x` (prefer `26.2+`).
  Basic A5 support landed in `26.0.0`. Older releases fall back to the legacy manager-device list
  carrying `/dev/devmm_svm`, which A5 hosts lack, causing container creation to fail naming that
  device. Read the installed version from
  `/usr/local/Ascend/Ascend-Docker-Runtime/ascend_docker_runtime_install.info`.
- **Device Manager runtime injection**: On A5, `libdcmi.so` links host UB libraries (`liburma.so.0`,
  `liburma_common.so.0`) under `/usr/lib64`. The chart sets `global.manufacturers.ascend.runtimeInjectsDriver: true`,
  runs `gpustack-operator-device-manager-ascend` under `RuntimeClass` `ascend` with
  `ASCEND_VISIBLE_DEVICES=0` (overridable via `deviceManager.env`), keeps read-only `/usr/local/Ascend`
  and `/usr/local/dcmi` mounts, and the operator image appends `/usr/lib64` last in `LD_LIBRARY_PATH`.
- **Ranktable version**: `/etc/hccl_rootinfo.json` must be absent (healthy default) or version
  `2.0`. Format versions map by generation: `1.0` for A2 (`910`/`910B`/`310P`), `1.2` for A3
  (`910C`), and `2.0` for A5 (`950`). A5 loads `libhccl_v2`, which rejects non-`2.0` files on
  multi-card jobs with `Config_Error_Ranktable` error `EI0014`.
- **Runtime mount change**: `ascend-docker-runtime` through `26.1.x` mounts `/etc/hccl_rootinfo.json`
  unconditionally when present; `26.2+` removed that default mount. Neither release mounts
  `/lib/route.conf`.

### Preflight host checks

On Atlas A5 (`950`) accelerators, `device-manager preflight` adds two node-level checks at depth
`declared` on every accelerator and under every mode:

| Check | Source | Healthy (`ok`) | Failing (`unavailable`) |
|---|---|---|---|
| `ascend-docker-runtime` | Installer file under `/usr/local/Ascend` | MindCluster `26.0.0` or newer | Older release or unreadable version |
| `hccl-ranktable` | `/etc/hccl_rootinfo.json` via `/host` | File absent or JSON `"version": "2.0"` | Other version, unparseable file, symlink, or unreadable host root |

An absent ranktable reports `ok`, whereas an unmounted or invalid `/host` root reports `unavailable`
so a dry run cannot confuse an uninspected host with a healthy node. Symlinks report `unavailable`
and name their target so the container never resolves an absolute host symlink inside its own root.

### Host RoCE endpoints

Ascend A5 *Host RoCE* (`roce:host`) supports two communication resource modes:

- **CANN 9.3 auto-generation**: On A5 Server/PoD nodes with Huawei 1825 NICs (firmware
  `>= SP560 1.0.1.1.B031`) and HDK `>= 26.2.RC1.B082`, HIXL auto-generates `roce:host`
  `LocalCommRes` in memory via DCMI using
  `ASCEND_GLOBAL_RESOURCE_CONFIG='{"comm_resource_config.protocol_desc":["roce:host"]}'` with no
  `/etc/hixlep` directory required.
- **Static endpoint files or `nic_topo_path`**: On third-party NICs (such as CX7), older HDKs, or
  650/standard cards, provision per-NPU endpoint JSON files at
  `/etc/hixlep/ub_endpoint_npu_<physical_id>.json` on the host, or pass
  `comm_resource_config.nic_topo_path` (flat or nested) in `ASCEND_GLOBAL_RESOURCE_CONFIG`.

No operator-managed workload declares a mandatory `hostPath: /etc/hixlep` (`Directory`) mount.
Components inspect `/etc/hixlep` through read-only `/host` (or via `device-manager` on tenant
`ModelDeployment` `Pod`s) and fall back to CANN 9.3 auto-generation when absent. When `/etc/hixlep`
exists as a real non-symlink directory without the expected regular non-symlink endpoint file,
startup fails closed (`SourceUnavailableError` or wrapper exit `1`).

## UB topology and RDMA

Ascend A5 separates two distinct *UB* planes across single-node topology, *RDMA* port discovery, and
telemetry ownership:

| Plane | Linux surface | Topology & Affinity | Counter scope |
|---|---|---|---|
| On-die scale-up *UB* / *URMA* | `/dev/ummu`, `/dev/uburma`, `topology.fabric` (`kind: ub`) | Pairwise `UB` (`fast`) between NPUs sharing a valid `ub` fabric domain | Not modeled as Linux *RDMA* ports |
| *UB*-bus Host *RoCE* DPU | `/sys/bus/ub/devices`, `/sys/class/infiniband/hrn5_*` | NPU-to-NIC affinity via DCMI V2 `dcmiv2_get_topo_info_by_device_id_and_nic_name` (`TOPO_TYPE_UB = 8` → `UB`/`fast`; `9`/`10`/error → `UNK`) | Standard sysfs `hw_counters`/`counters` and host-netns `ethtool` on `gpustack_rdma_*` |

- **DCMI V1 vs V2 enum gate**: `TOPO_TYPE_UB` (`8`) applies strictly under DCMI V2
  (`in.dcmi.APIVersion() == dcmi.APIVersionV2`); under DCMI V1, `8` is `TOPO_TYPE_BUTT` and maps to
  `UNK` before sysfs PCIe fallback.
- **`ub-host-device-cni` netdev fallback**: When `ub-host-device-cni` moves an `ens*` interface into
  a `Pod` netns, `device/net` disappears while `ports/<P>/gid_attrs/ndevs/*` keeps the interface name.
  The *RDMA* reader preserves `netdev` metadata via `gid_attrs/ndevs/*` (skipping empty/`EINVAL`
  slots), while host-netns `ifindex` checks silently skip container-moved netdevs for `ethtool` and
  netdev stats without failing sysfs reads.
- **Proprietary counter boundary**: `gpustack-operator` uses read-only sysfs and Generic Netlink
  with zero CLI subprocesses. Proprietary HiNIC5 counters (`hinicadm5 counter`) and verbs object
  counts (`rdma resource show`) belong to MindCluster `dpu-exporter`; disable
  `deviceManager.metrics.interface.enabled` (`--no-interface-metrics`) when delegating *RDMA*
  telemetry externally.

## Conditional host mounts

On Ascend A5 (`status.detail.family` equal to `"950"`), `device-manager` inspects host files through
`/host` (`ReadOnlyHostFS`) at `Allocate` time and conditionally mounts valid entries read-only across
`ascend-docker-runtime` releases:

| Host path | Mount condition | Skip behavior |
|---|---|---|
| `/etc/hccl_rootinfo.json` | Regular non-symlink file (`<= 1 MiB`) containing JSON `"version": "2.0"` | Absent, symlinked, oversized, or non-`2.0` files are skipped with a diagnostic log; allocation succeeds |
| `/lib/route.conf` | Regular non-symlink file; resolves merged-usr `/lib` → `/usr/lib` inside `/host` | Absent, symlinked, or non-regular files are skipped with a diagnostic log; allocation succeeds |
| `/etc/hixlep` | Real non-symlink directory (read-only) | Absent, symlinked, non-directory, or overlapping paths are skipped with a diagnostic log; allocation succeeds |

- **Non-A5 exclusion**: Ascend `910`, `910B`, `910C`, `310P` and `310B` never receive any of the
  three mounts.
- **Overlap detection**: Path-component overlap checks (equal, ancestor, or descendant) run across
  both container `volumeMounts` and earlier response mounts so `/etc` or
  `/etc/hixlep/ub_endpoint_npu_0.json` mounts yield cleanly while non-colliding sibling paths (such
  as `/etc/hixlep2`) still mount.
- **Host-root confinement**: `deviceManager.hostRootMount.enabled` (default `true`) mounts `/`
  read-only at `/host` on the `main` container only (never `stage-libs`). `os.OpenRoot` confines
  `etc`, `proc` and `usr` reads to `O_RDONLY` with `os.SameFile` checks and rejects symlinks.
  Setting `deviceManager.hostRootMount.enabled=false` skips all three mounts without failing
  allocations.
- **UB RDMA user-space libraries**: The RDMA allocator reuses `/host` at `Allocate` time to mount
  verified `0xcc08:0x8200` `hrn5` provider files read-only (from host `rdma_devices.conf` and
  `<collection>.list` with built-in `hrn5` fallback), never emitting `ASCEND_RDMA_DEVICES`.

## ModelDeployment matrix

On Ascend A5 (`AcceleratorType` *`status.detail.family`* `"950"`), `ModelDeployment` selects UB/URMA
versus Linux Host RDMA from the engine and *`roles[].resources.interface`*. Nodes publishing
`fabric.kind=ub` serve UB/URMA with `interface: 0`; Host RDMA grants `device.gpustack.ai/rdma.shared`
for every positive interface count (with `feature.gpustack.ai/rdma.count > N-1` placement pinning at
`>= 2`), never AWS EFA.

| Scenario | Interface | Operator selection | User requirement |
|---|---|---|---|
| **UB (`ub_ctp`)**, intra-SuperPod | `0` (omitted) | Selects on-die UB/URMA defaults (`vLLM` `ASCEND_LOCAL_COMM_RES='{"version":"1.3"}'`, `SGLang` `ASCEND_MF_TRANSFER_PROTOCOL=device_urma`) with no `/etc/hixlep` mount | Managed role; omit *`resources.interface`* |
| **UBG (`ub_rtp:device`)**, cross-SuperPod | `0` (omitted) | Same on-die UB path with no `/etc/hixlep` mount | Pass `ASCEND_GLOBAL_RESOURCE_CONFIG` in *`roles[].env`* |
| **UBoE (`uboe:device`)** | `0` (omitted) | Same on-die UB path with no `/etc/hixlep` mount | Pass `ASCEND_GLOBAL_RESOURCE_CONFIG` in *`roles[].env`* |
| **Host RoCE (`roce:host`)** | `> 0` on both `Prefill` and `Decode`, or `KVCache` `Server` | Grants `device.gpustack.ai/rdma.shared`, defaults `ASCEND_GLOBAL_RESOURCE_CONFIG` to `roce:host`, and wraps `vLLM` startup to inject outer `ascend_local_comm_res_path: "/etc/hixlep"` only when `/etc/hixlep` is mounted | `vLLM` only with converged `"950"`; optional `/etc/hixlep` on CX7 or older HDKs |
| **Aggregated `Server`** (no KV connector) | `0`, or `> 0` on single-`Pod`, multi-`Pod`, or Elastic EP `Server` | Grants `device.gpustack.ai/rdma.shared` + `IPC_LOCK`/`SYS_RESOURCE` when `interface > 0`; renders no KV connector or Host RoCE wrapper | Single-`Pod` `Server` works on any engine without activating Host RoCE |
| **Constrained static-UB / custom take-over** | `0` or `> 0` | Skips operator CLI, KV/transfer env, and Host RoCE wrapper synthesis; sets `status.roles[].unmanaged: true`; grants `device.gpustack.ai/rdma.shared` + `IPC_LOCK`/`SYS_RESOURCE` when `interface > 0` | Use *`roles[].command`* take-over and *`additionalVolumes`* with `instance-host-path-volume-allowed: "true"` |

- **Ascend A5 `vLLM` `hostPID` default**: When *`roles[].hostPID`* is unset, managed Ascend A5
  (`"950"`) `vLLM` roles default `pod.spec.hostPID: true` so `vllm-ascend` CPU binding can locate
  and pin host `uvb_poll_window_thread` threads. Ascend A2/A3, `SGLang`, *`command`* take-over, and
  non-Ascend roles default `false`. Set `roles[].hostPID` explicitly to override (`false` under
  `baseline`/`restricted` Pod Security Standards, or `true` on take-over roles that run `vLLM`).
- **Symmetric pair interfaces**: Set *`resources.interface > 0`* on both `Prefill` and `Decode`;
  asymmetric requests fail admission.
- **Tenant `/host` exclusion**: `ModelDeployment` tenant engine `Pod`s never mount `/host`. They
  receive `/etc/hixlep` read-only from `device-manager` when present on the host, or from user
  *`additionalVolumes`*.
- **Startup wrapper**: For `vLLM` A5 Host RoCE KV connectors, the operator wraps `Command`
  (`sh -c ... sh <origCmd...>`) and defaults
  `ASCEND_GLOBAL_RESOURCE_CONFIG='{"comm_resource_config.protocol_desc":["roce:host"]}'`.
- **Outer connector path**: At startup, the wrapper injects outer
  `kv_connector_extra_config.ascend_local_comm_res_path: "/etc/hixlep"` (via
  `GPUSTACK_ENGINE_SENTINEL_ENABLE=0 python3 -S`, never touching inner `MultiConnector` children)
  only when `/etc/hixlep` is a real non-symlink directory with no explicit override
  (`ASCEND_LOCAL_COMM_RES`, `local_comm_res_path`, or flat/nested `nic_topo_path`). Otherwise it
  runs `exec "$@"` directly in POSIX `sh`.
- **Mount yielding**: `device-manager` skips `/etc/hixlep` when user *`additionalVolumes`* already
  covers or overlaps `/etc/hixlep`, while the startup wrapper still applies unless suppressed by
  explicit env overrides.
- **Role and engine exclusions**: `RoleEncode` (`kind: Encode`) and `SGLang` never receive
  `/etc/hixlep` or `ASCEND_LOCAL_COMM_RES` on KV legs. `SGLang` A5 *PD* rejects
  *`resources.interface > 0`* unless a bound `KVCache` pool uses `RDMA` (or remote Host RoCE weight
  delivery applies).
- **Host-path gate**: Conditional `device-manager` `/etc/hixlep` mounting works with
  `instance-host-path-volume-allowed` set to `false`; static-UB *`command`* take-over requires
  `true`.

## KVCacheBackend matrix

On `KVCacheBackend` member groups using `protocol: CANN` and `medium: DRAM`, omitting
*`fabricInterfaceCount`* keeps the group off Host RDMA (A2/A3 and A5 UB/UBG/UBoE). Setting
*`fabricInterfaceCount >= 1`* enables Ascend A5 Host RoCE (`roce:host`):

| Scenario | Configuration | Resulting behavior |
|---|---|---|
| **A5 UB (`ub_ctp`)** | `protocol: CANN`, `medium: DRAM`, omit *`fabricInterfaceCount`* | On-die UB path; no Host RDMA grant, no `/host` mount, Mooncake defaults `ASCEND_LOCAL_COMM_RES` |
| **A5 UBG (`ub_rtp:device`)** | `protocol: CANN`, omit *`fabricInterfaceCount`*, set *`extraEnv`* `ASCEND_GLOBAL_RESOURCE_CONFIG` | Same non-RDMA `Pod` template with `'{"comm_resource_config.protocol_desc":["ub_rtp:device"]}'` |
| **A5 UBoE (`uboe:device`)** | `protocol: CANN`, omit *`fabricInterfaceCount`*, set *`extraEnv`* `ASCEND_GLOBAL_RESOURCE_CONFIG` | Same non-RDMA `Pod` template with `'{"comm_resource_config.protocol_desc":["uboe:device"]}'` |
| **A5 Host RoCE (`roce:host`)** | `protocol: CANN`, `medium: DRAM`, *`fabricInterfaceCount >= 1`* | Grants `hostNetwork`, `dnsPolicy: ClusterFirstWithHostNet`, `IPC_LOCK` + `SYS_RESOURCE`, `device.gpustack.ai/rdma.shared` (with `feature.gpustack.ai/rdma.count > N-1` affinity at `>= 2`), read-only `/etc` at `/host/etc` (`ascend-host-etc`), defaulted `ASCEND_LOCAL_COMM_RES=""`, and startup probe wrapper |
| **A5 Host RoCE override** | `protocol: CANN`, *`fabricInterfaceCount >= 1`*, user *`extraEnv`* or overlapping *`hostPaths`*/*`localDisks`* | Keeps Host RDMA grant; yields `/host/etc` mount on path overlap and yields `ASCEND_*` defaults and wrapper when declared |
| **Non-A5 Ascend A2/A3** | `910B`/`910C`, `protocol: CANN`, `medium: DRAM`, omit *`fabricInterfaceCount`* | Legacy `ascend` rendering (`aclrtMallocHost`); no Host RDMA grant or `/host/etc` mount |

Defaulted Host RoCE behavior on `CANN` members (`fabricInterfaceCount >= 1`):

- `ASCEND_LOCAL_COMM_RES=""` is defaulted when absent from *`extraEnv`*.
- When `ASCEND_GLOBAL_RESOURCE_CONFIG` is omitted from *`extraEnv`*, the container runs
  `["sh", "-c", <script>, "sh"]` (preserving `Args` past `$0` into `exec mc_store_rest_server "$@"`).
  Non-empty `ASCEND_LOCAL_COMM_RES` skips probing and exports `roce:host`.
- Otherwise the wrapper probes `/etc/hixlep` then `/host/etc/hixlep` (non-symlink directories,
  including `/host/etc`). A present directory requires regular non-symlink `ub_endpoint_npu_0.json`
  (failing closed otherwise) and exports `local_comm_res_path`; an absent directory exports
  `'{"comm_resource_config.protocol_desc":["roce:host"]}'` for CANN 9.3 auto-generation.
- Admission suppresses the idle *`fabricInterfaceCount`* warning on `CANN` and rejects
  *`localDisks[].path`* overlapping `/host/etc` when the read-only host `/etc` mount is present.

Illustrative Ascend A5 UBG `KVCacheBackend` manifest (use `uboe:device` for UBoE, or set
`fabricInterfaceCount: 1` for Host RoCE):

```yaml
apiVersion: worker.gpustack.ai/v1
kind: KVCacheBackend
metadata:
  name: ascend-a5-ubg-cache
spec:
  transport:
    protocol: CANN
  connection:
    managed:
      leader: {}  # replicas, allocationStrategy and multiTenancy default
      members:
        - nodeSelector:
            kvcache-ascend-a5: "true"
          medium: DRAM
          image: gpustack/mirrored-mooncake:0.3.14-cann9.2-a5  # A5 (950PR/950DT) CANN build
          capacityPerMember: 32Gi
          extraEnv:
            - name: ASCEND_GLOBAL_RESOURCE_CONFIG
              value: '{"comm_resource_config.protocol_desc":["ub_rtp:device"]}'
          hostPaths:
            - path: /usr/local/Ascend/driver
              mountPath: /usr/local/Ascend/driver
              type: Directory
              readOnly: true
            - path: /usr/local/dcmi
              mountPath: /usr/local/dcmi
              type: Directory
              readOnly: true
            - path: /usr/local/bin/npu-smi
              mountPath: /usr/local/bin/npu-smi
              type: File
              readOnly: true
```

## Remote delivery matrix

On Ascend A5 remote weight delivery (`hixl`, CANN 9.2+ on `vLLM` and `SGLang`, with CANN 9.3
`model-transfer` recipe support), source Helm value `modelTransfer.ascend.hostRoCE.enabled` (default
`false`) opts `gpustack-operator-model-transfer-ascend` into Host RoCE, while
`roles[].resources.interface > 0` enables Host RoCE on eligible target roles (`Server` and symmetric
*PD* pairs; `Encode` and asymmetric *PD* pairs are rejected).

| Scenario | Configuration | Resulting behavior |
|---|---|---|
| **A5 UB default** | `hostRoCE.enabled: false`, target `interface: 0` | Target defaults `ASCEND_LOCAL_COMM_RES='{"version":"1.3"}'`; uses `ub_ctp:device` and `aclrtMallocHost` with no `/etc/hixlep` |
| **A5 UB H2H** | Set `ASCEND_GLOBAL_RESOURCE_CONFIG='{"comm_resource_config.protocol_desc":["ub_ctp:host"]}'` on source and target | Pure Host-to-Host UB over `ub_ctp:host` using `aclrtMallocHost`; no `/etc/hixlep` or `hostNetwork` |
| **A5 UBG** | Set `ASCEND_GLOBAL_RESOURCE_CONFIG='{"comm_resource_config.protocol_desc":["ub_rtp:device"]}'` on source and target | Cross-SuperPod UBG over `ub_rtp:device` using `aclrtMallocHost`; no `/etc/hixlep` or `hostNetwork` |
| **A5 UBoE** | Set `ASCEND_GLOBAL_RESOURCE_CONFIG='{"comm_resource_config.protocol_desc":["uboe:device"]}'` on source and target | UBoE over `uboe:device` using `aclrtMallocHost`; no `/etc/hixlep` or `hostNetwork` |
| **A5 Host RoCE** | Source `hostRoCE.enabled: true` + target `interface > 0` | Grants target `device.gpustack.ai/rdma.shared` (with `rdma.count > N-1` affinity at `>= 2`), defaults `roce:host`, mounts `/host` RO on source `worker` (`hostRootMount.enabled: true`), conditionally mounts `/etc/hixlep` on target via `device-manager`, probes `/etc/hixlep` with CANN 9.3 auto-gen fallback, and uses `2 MiB`-aligned `mmap` |
| **Non-A5 A2/A3** | `910B`/`910C`, `hostRoCE.enabled: false`, `interface: 0` | Legacy `hixl` path using `aclrtMallocHost`; no `/etc/hixlep`, `/host`, or `hostNetwork` |

### Source and SDK rules

- **Host RoCE source `DaemonSet`**: `modelTransfer.ascend.hostRoCE.enabled: true` applies
  `hostNetwork: true`, `ClusterFirstWithHostNet`, default `ASCEND_GLOBAL_RESOURCE_CONFIG`
  (`'{"comm_resource_config.protocol_desc":["roce:host"]}'`) on `worker`, and (when
  `modelTransfer.hostRootMount.enabled` is `true`, the default) mounts host `/` read-only at
  `/host` on `worker` only—never on `broker`, `stage-libs`, `nvidia`, or `amd`.
- **Ports and UDS control**: Under `hostNetwork: true`, the broker exposes only `:9251` on the host
  namespace (CSI clients dial `<sourcePodIP>:9251` with TLS SNI `<daemonSetName>.<namespace>.svc`);
  broker-worker private HTTP control uses `/run/model-transfer-sockets/{control,worker}.sock` UDS
  (keeping `/run/model-transfer/bootstrap` read-only on `worker`) instead of loopback `9250`/`9252`,
  while HIXL rendezvous binds an ephemeral port on `status.podIP`.
- **Same-image drained rollout**: Source `Pod` templates stamp `model-transfer.gpustack.ai/config-hash`
  covering image, `hostNetwork`, `dnsPolicy`, `env`, and `hostRootMount` (`host-root-dir`) so
  `ModelTransferImageReconciler` drains and replaces `Pod`s when toggling `hostRoCE.enabled` or
  `hostRootMount.enabled` at the same image tag.
- **Mixed-fleet `nodeSelector`**: `modelTransfer.nodeSelector` applies to all vendor source
  `DaemonSet`s (`nvidia`, `amd`, `ascend`). Narrowing it on a running cluster deletes `Pod`s on
  excluded nodes immediately, bypassing `OnDelete` drain.
- **CANN 9.3 packaging and Stage A/B tags**: `pack/model-transfer/Dockerfile` and `hack/package.sh`
  build the CANN `9.3` recipe (`CANN_VERSION=9.3`, `HIXL_COMMIT` `cf861718...` with
  `001_channel_generation.patch`, producing `-cann9.3-a5` tags), enforcing build-time `nm -D`
  symbol-pairing gates (`HIXL_DATADIST_MISMATCH` on `libllm_datadist.so`, `HIXL_PYTHON_MISMATCH` on
  Python `hixl*.so`) and a `MemDesc(0, 0).local_only` check. Chart `modelTransfer.images.ascend`
  defaults to the published multi-arch `gpustack/model-transfer:v0.1.2-cann9.3-a5` image.
- **Python SDK HIXL 9.3 alignment**: `RealHixlAPI` checks writable boolean `MemDesc(0, 0).local_only`
  (raising `VersionMismatchError` when absent). `HixlSourceBackend` treats HIXL 9.3
  `RESOURCE_EXHAUSTED` (`203900`) on `transfer_async` as a clean pre-post `SourcePrePostError`
  (`stage: "submit"`) without quarantining the generation.
- **Python SDK `Hixl.initialize()`**: `build_hixl_init_options()` preserves `"BufferPool": "0:0"`,
  normalizes nested `comm_resource_config.protocol_desc`, and honors explicit `ASCEND_LOCAL_COMM_RES`,
  explicit file `local_comm_res_path`, and explicit `comm_resource_config.nic_topo_path` (flat or
  nested).
- **Host endpoint probe**: When none of those overrides is set under `roce:host`, the SDK probes
  `/host/etc/hixlep` then `/etc/hixlep` (rejecting symlinks on directory and leaf file). If a
  directory exists, it resolves `aclrtGetDevice` and `aclrtGetPhyDevIdByUserDevId` to
  `<dir>/ub_endpoint_npu_<phy_id>.json` (failing closed with `SourceUnavailableError`, never
  defaulting to NPU `0`); if absent, it omits `local_comm_res_path` for CANN 9.3 auto-generation.
- **Host buffer allocation**: When `protocol_desc` selects `"roce:host"`, both source (`AclHostOwner`)
  and target (`BorrowedAclOwner`) allocate `2 MiB`-aligned private anonymous `mmap` buffers
  registered as `MEM_HOST`, release idempotently by allocator kind, and quarantine mappings if
  `close()` is refused. Non-`roce:host` paths use `aclrtMallocHost`.
- **Bundled wheel precedence**: Target engine bootstrap skips installing the host-staged wheel when
  `gpustack_model_transfer` is already preinstalled; upgrade or omit stale preinstalled wheels in
  CANN 9.2+ engine images to pick up A5 options and `roce:host` `mmap`.

Source Helm values for UB H2H, UBG, or UBoE (for Host RoCE, set `ascend.hostRoCE.enabled: true` and
omit `env.ASCEND_GLOBAL_RESOURCE_CONFIG`):

```yaml
modelTransfer:
  nodeSelector:
    ascend.gpustack.ai/generation: a5  # admin-supplied node label
  ascend:
    hostRoCE:
      enabled: false  # keeps hostNetwork and /host off for UB-family paths
  env:
    # ["ub_ctp:host"] for UB H2H, ["ub_rtp:device"] for UBG, ["uboe:device"] for UBoE
    ASCEND_GLOBAL_RESOURCE_CONFIG: '{"comm_resource_config.protocol_desc":["ub_ctp:host"]}'
```

---

**See also** — [Vendor Prerequisites](../docs/getting-started/vendor-prerequisites/index.md#ascend) (Ascend host setup) · [Preflight Checks](../docs/modules/devices/preflight/index.md#ascend-a5-host-checks) (A5 preflight checks) · [Network Topology](rdma-network-topology.md#single-node-accelerator-topology) (single-node topology and 13 RDMA counters) · [Prefill and Decode](../docs/modules/model-deployment/prefill-decode/index.md#ascend-a5-topologies) (`ModelDeployment` A5 topologies) · [KV Cache Backend](../docs/modules/kv-cache/backend/index.md#ascend) (`CANN` cache members) · [Remote Weight Delivery](../docs/modules/model-delivery/remote/index.md#ascend) (Ascend remote transfer) · [Parameters](model-deployment-parameters.md#transfer-parameters) (synthesized transfer keys)
