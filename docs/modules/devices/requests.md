# Accelerator Requests

`Pod` admission webhooks validate accelerator requests and compute quota units at creation for every
`Pod` carrying `kueue.x-k8s.io/queue-name`. Unlabeled `Pod`s bypass these checks and credit folds.
See [Pool troubleshooting](#pool-troubleshooting) to inspect pool capacity and `Pending` workloads.

## Contents

- [Accelerator resource families](#accelerator-resource-families)
- [Request rules](#request-rules)
- [RDMA resource requests](#rdma-resource-requests)
- [Legacy request migration](#legacy-request-migration)
- [Limitations](#limitations)
- [Pool troubleshooting](#pool-troubleshooting)

## Accelerator resource families

GPUStack separates software slicing and hardware partitioning into disjoint resource families:

| Family | Mechanism | Isolation | Example |
|---|---|---|---|
| **Logical slicing** (`.sliced*`) | Software sharing of an unpartitioned card | Vendor runtime or preload shim caps VRAM and compute ([Isolation mode selection](#isolation-mode-selection)) | `50%` of an NVIDIA A10G |
| **Physical partitioning** (`.partitioned*`) | Hardware instance on a MIG-enabled card | Hardware partition materialized by Device Manager | NVIDIA `mig-3g.40gb`, T-Head `mig-4g.48gb`, Hygon `mig-2g.15gb` |

A partitioned card advertises **only** `.partitioned*` keys; an unpartitioned card advertises
**only** `<base>`, `.shared`, and `.sliced*` keys. Those populations map to the four `InstanceType`
views (`EX`, `SH`, `SL`, and `PT`).

### Resource keys

`<base>` is the vendor extended resource (`nvidia.com/gpu`, `huawei.com/npu`, `amd.com/gpu`,
`intel.com/gpu`, and others in [Accelerator Support](../../../README.md#accelerator-support)):

| Key | Provider | Eligible cards | Request value | `Node` capacity |
|---|---|---|---|---|
| `<base>` | Device plugin (`Exclusive`) | Unpartitioned | Whole card count | Healthy tokens |
| `<base>.shared` | Device plugin (`Shared`) | Unpartitioned | Distinct cards on one `Node` (`1` of `10` shares per card) | Healthy tokens |
| `<base>.sliced` | Device plugin (`Sliced`) | Logically sliceable | Always `1` | Healthy tokens |
| `<base>.sliced.units` | Node capacity | Logically sliceable | **Webhook-derived** (never set manually) | Cards × `1,600,000` |
| `<base>.sliced.cores-percentage` | Node capacity | Logically sliceable | `(0, 100]` (defaults to `100`) | Sum of card budgets |
| `<base>.sliced.memory-percentage` | Node capacity | Logically sliceable | `(0, 100]` | Sum of card budgets |
| `<base>.sliced.memory-mib` | Node capacity | Logically sliceable | Positive MiB `<=` card VRAM | Sum of card budgets |
| `<base>.partitioned` | Device plugin (`Partitioned`) | Partitioned | Always `1` | Healthy tokens |
| `<base>.partitioned.units` | Node capacity | Partitioned | **Webhook-derived** (never set manually) | Cards × `1,600,000` |
| `<base>.partitioned.<kind>-<profile>` | Node capacity | Partitioned | Always `1` | `allocated + remaining` |

- **Webhook-owned `.units` keys**: The `Pod` webhook overwrites `.units` from slice memory or
  partition VRAM to charge Kueue `credits.gpustack.ai/<manufacturer>`.
- **Token binding**: `<base>`, `.shared`, and `.sliced` tokens bind specific cards in kubelet, while
  `.partitioned` tokens are fungible counts resolved by Device Manager at `Allocate`.
- **External shared keys**: When `allocator.external.shared.enabled` is `true`, standalone `Pod`s
  requesting `<base>.shared` are rewritten to the configured external `resourceName` (Pattern A) or
  `<base>` (Pattern B, 10 shares/card). `Job`, `Deployment`, and other controller `Workload`
  templates must request that target key directly so Kueue evaluates quota before `Pod` creation;
  requesting `<base>.shared` in a controller template under Pattern B or a custom Pattern A key
  stays `Pending` in Kueue because nodes advertise `<sharedRes>` or `<base>` instead.
- **Whole-card-only vendors**: Biren (`birentech.com/gpu`), Denglin (`denglinai.com/gpu`),
  Enflame (`enflame.com/gcu`), Intel (`intel.com/gpu`), and Kunlunxin (`kunlunxin.com/xpu`)
  support `Exclusive`, `Shared`, and `External` modes and do not advertise `.sliced*`
  or `.partitioned*` keys.

### Pod request examples

Submit `Pod`s on a pool's namespace `LocalQueue` (`ENTRANCE` on `kubectl get instancetypes`).

**Exclusive** (two whole cards):

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: exclusive-pod
  labels:
    kueue.x-k8s.io/queue-name: <local-queue>
spec:
  containers:
    - name: main
      image: ubuntu:24.04
      command:
        - sleep
        - "3600"
      resources:
        limits:
          nvidia.com/gpu: "2"
```

**Shared** (one unisolated `1/10` share on each of two distinct cards on one `Node`; for `>= 2`
cards, the webhook injects `acceleratable.feature.gpustack.ai/<group>.count Gt N-1`):

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: shared-pod
  labels:
    kueue.x-k8s.io/queue-name: <local-queue>
spec:
  containers:
    - name: main
      image: ubuntu:24.04
      command:
        - sleep
        - "3600"
      resources:
        limits:
          nvidia.com/gpu.shared: "2"
```

**Whole-card vendors** (Biren `birentech.com/gpu`, Denglin `denglinai.com/gpu`, Enflame
`enflame.com/gcu`, Intel `intel.com/gpu`, and Kunlunxin `kunlunxin.com/xpu`; append `.shared` for
shared mode, with no `.sliced*` or `.partitioned*` keys):

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: intel-xpu-pod
  labels:
    kueue.x-k8s.io/queue-name: <local-queue>
spec:
  containers:
    - name: main
      image: ubuntu:24.04
      command:
        - sleep
        - "3600"
      resources:
        limits:
          intel.com/gpu: "1"  # or intel.com/gpu.shared: "1"
```

**Logical slice** (`50%` VRAM and `40%` compute on one card):

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: sliced-pod
  labels:
    kueue.x-k8s.io/queue-name: <local-queue>
spec:
  containers:
    - name: main
      image: ubuntu:24.04
      command:
        - sleep
        - "3600"
      resources:
        limits:
          nvidia.com/gpu.sliced: "1"  # always "1"
          nvidia.com/gpu.sliced.memory-percentage: "50"  # or .sliced.memory-mib, never both
          nvidia.com/gpu.sliced.cores-percentage: "40"  # optional, default: "100"
```

**Physical partition** (one `3g.40gb` MIG instance):

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: partitioned-pod
  labels:
    kueue.x-k8s.io/queue-name: <local-queue>
spec:
  containers:
    - name: main
      image: ubuntu:24.04
      command:
        - sleep
        - "3600"
      resources:
        limits:
          nvidia.com/gpu.partitioned: "1"  # always "1"
          nvidia.com/gpu.partitioned.mig-3g.40gb: "1"  # always "1"
```

### Instance API requests

An `Instance` declares whole cards, one logical slice, or one hardware partition in
*`spec.resources`* ([GPU Instance Configuration](../instances/configuration.md#resource-requests)):

```yaml
apiVersion: worker.gpustack.ai/v1
kind: Instance
metadata:
  name: partitioned-instance
  namespace: team-a
spec:
  type: gpustack--nvidia-h100-80gb-hbm3-linux-amd64
  image: ubuntu:24.04
  command:
    - sleep
    - infinity
  resources:
    accelerator: "1"  # integer whole cards, or "1" for sliced/partitioned requests
    # acceleratorSlicedMemoryPercentage: 50
    # acceleratorSlicedCoresPercentage: 50
    acceleratorPartitionedProfile: 3g.40gb  # mutually exclusive with slice percentages
  volume:
    ephemeral:
      capacity: 10Gi
```

Admission rejects unknown partition profiles (listing offered profiles), partitioning on unsupported
vendors or unpartitioned pools, slice percentages on pools without logical slicing, non-`1` card
counts on slice/partition requests, and whole-card counts exceeding *`status.accelerator.capacity`*.
Host CPU and RAM scale by card count or slice/partition VRAM share.

### Preferred accelerator placement

Steer kubelet's intra-node device selection to specific cards by setting a `Pod` annotation for
whole, shared, or logical-slice requests:

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: preferred-card-pod
  labels:
    kueue.x-k8s.io/queue-name: <local-queue-name>  # required; selects the pool LocalQueue and Pod webhook
  annotations:
    device.gpustack.ai/accelerator.preferred-index: "3,1"  # comma-separated Devices index order
    # device.gpustack.ai/accelerator.preferred-id: "GPU-...,GPU-..."  # takes precedence over preferred-index
spec:
  nodeSelector:  # optional; annotations select cards inside one node, so constrain the node separately
    kubernetes.io/hostname: gpu-node-0
  containers:
    - name: main
      image: ubuntu:24.04
      resources:
        limits:
          nvidia.com/gpu: "2"
```

- **Annotation precedence**: Presence of `device.gpustack.ai/accelerator.preferred-id` (even when
  empty) overrides `device.gpustack.ai/accelerator.preferred-index`.
- **Value matching**: Match comma-separated IDs or indices against the node's
  `Devices.spec.groups[].accelerators[]` (`id` or `index`); whitespace and duplicates are ignored.
- **Advisory intra-node hint**: Applies only inside the scheduled `Node` via
  `GetPreferredAllocation`; unavailable, cross-node, or insufficient cards fall back to other
  node cards. For logical slices, if every card lacks the requested units, a fallback hint can still
  be returned and `Allocate` rejects overcommitment.
- **Selection order**: Over-specified lists take the highest-priority available cards up to the
  request size, returned in ascending hardware order.
- **Unsupported modes**: Hardware partitioning (`Partitioned` / MIG) ignores preferred-card
  annotations.
- **Pod scope**: Both annotations apply at `Pod` scope across all containers requesting accelerators.

### Required accelerator placement

Confine a `Pod` to named cards, with no fallback. Set the annotation when the `Pod` is created, and
pin the `Node` that holds the cards:

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: required-card-pod
  labels:
    kueue.x-k8s.io/queue-name: <local-queue-name>  # required; without it the Pod fails instead of waiting
  annotations:
    device.gpustack.ai/accelerator.required-id: "GPU-..."  # comma-separated Devices accelerator IDs
    device.gpustack.ai/accelerator.pool: "pool-a"  # only for a card assigned to a resource pool
spec:
  nodeSelector:
    kubernetes.io/hostname: gpu-node-0
  containers:
    - name: main
      image: ubuntu:24.04
      resources:
        limits:
          nvidia.com/gpu: "1"
```

- **`Managed` mode only**: The `Node` must hand out its cards through GPUStack, see
  [Claims on External nodes](#claims-on-external-nodes).
- **Busy cards**: The `Pod` stays `Pending` until the required cards free, even with other cards idle.
- **Request size**: Name at least as many cards as the largest request in the `Pod`.
- **Empty value**: A present but empty annotation allows no card.
- **Same claim per PodSet**: `Pod`s of one PodSet with different claims are held.
- **Unlabeled `Pod`s**: Without a queue label, a `Pod` whose cards are busy fails with
  `UnexpectedAdmissionError`.
- **Preferred annotations**: They still order the cards the claim allows.

### Resource pool accelerators

Reserve cards for the `Pod`s of one resource pool by annotating the `Devices` object named after the
`Node` with a JSON object from accelerator ID to pool name:

```bash
kubectl annotate devices <node> --overwrite \
  device.gpustack.ai/accelerator.pools='{"GPU-...": "pool-a"}'
```

Remove the annotation to release the cards and clear the copy on the `Node`:

```bash
kubectl annotate devices <node> \
  device.gpustack.ai/accelerator.pools-
```

Older operator builds return `503` on a `v1` write; use `devices.v1alpha1.worker.gpustack.ai` there.

- **`Managed` mode only**: A pool holds its cards only on `Node`s in `Managed` mode, see
  [Claims on External nodes](#claims-on-external-nodes).
- **Pool `Pod`s**: A `Pod` annotated `device.gpustack.ai/accelerator.pool` takes only cards of that pool.
- **Ordinary `Pod`s**: A `Pod` without the annotation never takes a pool card, idle or not, in any
  request mode.
- **Unreadable record**: Invalid JSON or an empty name withholds every card of the `Node` from new
  `Pod`s.
- **Deleted `Devices`**: The device manager creates the object again with the record it had. Deleting it
  therefore releases no card; remove the annotation instead.
- **Record owner gone**: Nothing expires the record; if GPUStack Server is permanently offline, run
  `kubectl annotate devices <node> device.gpustack.ai/accelerator.pools-` (and
  `kubectl annotate node <node> device.gpustack.ai/accelerator.pools-last-known-` if `Devices` is
  absent) to release its cards. Do not run this while GPUStack Server is still running or only
  temporarily down: ordinary `Pod`s could take cards the Server still counts as pool cards, and a
  running Server writes the record back.
- **Running `Pod`s**: A `Pod` keeps the card it holds when that card joins a pool. Check the card is
  free before relying on it.
- **Capacity views**: `InstanceType` and `Node` capacity still count pool cards.
- **Queueing delay**: A held `Workload` keeps its quota for about 30 s per retry, so waiting ordinary
  `Pod`s can delay a pool `Pod` whose card is idle.
- **Priority**: The queue preempts lower-priority `Workload`s. A pool `Pod` given a higher priority can
  evict running ordinary `Pod`s.
- **Trust boundary**: The annotations steer placement and do not authorize it. Restrict who may set
  them.

### Claims on External nodes

Resource pools and required cards need a `Node` in allocator mode `Managed`. On a `Node` in
[`External` mode](../../getting-started/vendor-prerequisites.md#external-plugin-reuse) the vendor's
device plugin picks the cards and reads neither annotation.

- **Held, not started**: A queued `Pod` that claims a pool or a card is not admitted to an `External`
  `Node`. It stays `Pending`, and the `Evicted` condition of its `Workload` names the claim and says it
  needs a `Node` in `Managed` mode ([how to read it](#diagnosing-pending-workloads)).
- **Mixed clusters**: Such a `Pod` prefers the `Managed` `Node`s of its queue. While none of them has
  room it can show the `External` message, and it goes on once one frees.
- **Switching a `Node` to `Managed`**: A held `Pod` is judged again about every 30 s and goes on without
  being created again.
- **What the preference needs**: The setting `workload-fit-affinity` and the Kueue feature gate
  `TASRespectNodeAffinityPreferred`, both on by default. With either off, pin the `Managed` `Node`s with
  a `nodeSelector`; otherwise the `Pod` can be held although one of them has room.

> **Known limit: a pool does not reserve cards on an `External` `Node`.** The vendor's device plugin can
> give a pool card to a `Pod` without a claim. A `Pod` without a queue label skips the check, so there
> its claim has no effect.

## Request rules

Admission groups containers by lifetime: standard *`spec.initContainers`* (without
`restartPolicy: Always`), *`spec.containers`*, and **native sidecars** (*`spec.initContainers`* with
`restartPolicy: Always`). Include full container `image` and `queue-name` labels when applying.

### Rule 1: Family and container group

All accelerator requests in a `Pod` must use **one family** and sit in **one container group**
(either init containers or app containers, never both, because kubelet holds init devices for the
`Pod`'s life while the scheduler charges `max(init, app)`):

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: mixed-family-pod
spec:
  containers:
    - name: a
      image: ubuntu:24.04
      resources:
        limits:
          nvidia.com/gpu: "1"
    - name: b
      image: ubuntu:24.04
      resources:
        limits:
          nvidia.com/gpu.sliced: "1"
          nvidia.com/gpu.sliced.memory-percentage: "50"
```

> `spec: Forbidden: a Pod may request only one accelerator family, found [exclusive sliced]`

### Rule 2: Logical slice count

A logical slice request must set `<base>.sliced` to `"1"` and specify **exactly one** of
`.sliced.memory-percentage` (`(0, 100]`) or `.sliced.memory-mib` (`(0, card VRAM]`). Use multiple
`Pod`s or whole cards for multi-GPU workloads:

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: invalid-slice-count
spec:
  containers:
    - name: main
      image: ubuntu:24.04
      resources:
        limits:
          nvidia.com/gpu.sliced: "2"
          nvidia.com/gpu.sliced.memory-percentage: "50"
```

> `spec.containers[0].resources.limits[nvidia.com/gpu.sliced]: Invalid value: "2": a logical slice request is always a single accelerator; multi-accelerator logical slicing is not supported yet`

### Rule 3: Partition count

A partition request must set `<base>.partitioned` to `"1"` and name a `.partitioned.<kind>-<profile>`
key:

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: invalid-partition-count
spec:
  containers:
    - name: main
      image: ubuntu:24.04
      resources:
        limits:
          nvidia.com/gpu.partitioned: "2"
          nvidia.com/gpu.partitioned.mig-1g.10gb: "1"
```

> `spec.containers[0].resources.limits[nvidia.com/gpu.partitioned]: Invalid value: "2": a partition request is always a single accelerator; request one Pod per instance`

### Rule 4: Partition profile

A `Pod` may request only **one** partition profile across all containers:

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: invalid-partition-profiles
spec:
  containers:
    - name: main
      image: ubuntu:24.04
      resources:
        limits:
          nvidia.com/gpu.partitioned: "1"
          nvidia.com/gpu.partitioned.mig-1g.10gb: "1"
          nvidia.com/gpu.partitioned.mig-3g.40gb: "1"
```

> `spec: Forbidden: a Pod may request only one partition profile, found [1g.10gb 3g.40gb]`

### Rule 5: Profile instance count

Each `.partitioned.<kind>-<profile>` key must equal `"1"`:

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: invalid-profile-count
spec:
  containers:
    - name: main
      image: ubuntu:24.04
      resources:
        limits:
          nvidia.com/gpu.partitioned: "1"
          nvidia.com/gpu.partitioned.mig-3g.40gb: "2"
```

> `spec.containers[0].resources.limits[nvidia.com/gpu.partitioned.mig-3g.40gb]: Invalid value: "2": a partition profile request must be exactly 1 instance`

### Rule 6: Slicing container count

At most **one** container per `Pod` may request `.sliced*` or `.partitioned*` keys:

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: multi-sliced-pod
spec:
  containers:
    - name: a
      image: ubuntu:24.04
      resources:
        limits:
          nvidia.com/gpu.sliced: "1"
          nvidia.com/gpu.sliced.memory-percentage: "50"
    - name: b
      image: ubuntu:24.04
      resources:
        limits:
          nvidia.com/gpu.sliced: "1"
          nvidia.com/gpu.sliced.memory-percentage: "50"
```

> `spec: Forbidden: at most one container may request a slicing family, found 2`

### Rule 7: Native sidecar requests

Restartable init containers (`restartPolicy: Always`) must not request accelerators because they
overlap both later init containers and app containers:

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: rejected-sidecar-pod
spec:
  initContainers:
    - name: log-shipper
      image: ubuntu:24.04
      restartPolicy: Always
      resources:
        limits:
          nvidia.com/gpu: "1"
  containers:
    - name: main
      image: ubuntu:24.04
```

> `spec.initContainers[0].resources.limits: Forbidden: a restartable init container (a native sidecar) may not request an accelerator; move the request to an app container`

## RDMA resource requests

Node-level RDMA keys (`device.gpustack.ai/rdma`, `rdma.shared` at `64` tokens/endpoint, and
`rdma.partitioned` for *SR-IOV* VFs) sit outside accelerator families, carry no `.units` keys, and
are unmetered by Kueue ([RDMA Operations](../rdma/operations.md#rdma-resource-requests) and
[NIC record inspection](../rdma/operations.md#nic-record-inspection)):

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: shared-rdma-pod
  labels:
    kueue.x-k8s.io/queue-name: <local-queue>
spec:
  containers:
    - name: main
      image: ubuntu:24.04
      resources:
        limits:
          nvidia.com/gpu.shared: "1"
          device.gpustack.ai/rdma.shared: "1"
```

### NUMA alignment conditions

Kubelet aligns an accelerator and an RDMA interface onto the same *NUMA* node only when all four
conditions hold:

- **Same container**: Both resource requests sit in the same container (`topologyManagerScope: container`).
- **NUMA hints present**: Whole, shared, and logical-slice accelerator tokens publish *NUMA* hints;
  fungible `.partitioned` tokens publish none.
- **Enforcing kubelet policy**: The `Node` runs `restricted` or `single-numa-node`
  ([Enabling NUMA alignment](../rdma/operations.md#enabling-numa-alignment) and
  [Result format](./preflight.md#result-format)).
- **Node-level capacity fit**: Kube-scheduler sees only node totals; if a `Node`'s free GPU and HCA
  sit on different sockets, kubelet rejects the `Pod` without rescheduling.

## Legacy request migration

- **Legacy `.sliced.mig-*` keys removed**: Replace legacy `<base>.sliced.mig-<profile>` requests
  with `<base>.partitioned: "1"` and `<base>.partitioned.mig-<profile>: "1"`. Remove stale capacity
  entries on development `Node`s (`/` escaped as `~1`):

  ```bash
  kubectl get node <node> -o json | jq -r '.status.capacity | keys[] | select(contains("mig-"))'
  kubectl patch node <node> --subresource=status --type=json \
    -p '[{"op":"remove","path":"/status/capacity/<escaped-key>"}]'
  ```

- **Per-container allocation annotation**: `device.gpustack.ai/accelerator.allocated` uses a
  per-container map; drain accelerator `Pod`s before upgrading Device Manager from legacy flat
  builds.
- **`.shared: N` counts distinct cards**: `InstanceType` `SH` `onceMaxRequest` now counts cards with
  a free share (`1/10` on one free card instead of legacy `10/10`).

## Limitations

- **Excluded MIG variants**: Profiles containing `+` (`+me`, `+me.all`, `+gfx`) are omitted because
  Kubernetes resource names forbid `+`.
- **Pool-wide whole-card cap**: Whole-card requests above a single `Node`'s card count but within
  pool *`status.accelerator.capacity`* are admitted and remain queued.
- **No manual `nvidia-smi mig -cgi` carving**: Hand-carved instances lack `Pod` annotations, skewing
  node capacity until reclaimed when idle.
- **Manual MIG mode toggle**: Switching hardware partitioning mode requires draining workloads,
  running the vendor tool, and restarting the Device Manager `DaemonSet` ([NVIDIA](./nvidia-mig.md#enabling-partitioning),
  [T-Head](./thead-mig.md#enabling-partitioning), [Hygon](./hygon-mig.md#enabling-partitioning)).
- **Shared card-count pin gaps**: Unqueued `.shared` `Pod`s on too few cards fail with
  `UnexpectedAdmissionError`, and template-derived `Job` / `JobSet` / `RayJob` `Workload`s or mixed
  partitioned `Node`s are not narrowed by the `Pod` webhook's `.count` affinity.
- **External shared multi-share placement**: On External `Shared` pools (`10` shares/card), requests
  above `1` share pack onto total free node shares and do not enforce distinct-card spread; `Job`
  and `Deployment` templates must request `<sharedRes>` (or `<base>` in Pattern B) directly.
- **Partition NUMA alignment**: Under `single-numa-node`, CPU/memory may lock to one socket while
  the only free MIG slot sits on another socket.

## Pool troubleshooting

### Isolation mode selection

```bash
kubectl get instancetypes -o wide
kubectl get devices <node> -o jsonpath='{.spec.groups[*].accelerators[*].status}'
```

| Mode | Request key | Expected signal | Next action |
|---|---|---|---|
| Exclusive | `<base>` | Non-zero `EX` on `InstanceType` | Request integer cards on unpartitioned `Node`s. |
| Shared | `<base>.shared` (or external `<sharedRes>`) | Non-zero `SH` (`10` shares/card) | `Managed`: `N` distinct cards on one `Node`; `External`: `N` shares from node total. |
| Logical slice | `<base>.sliced` | Non-zero `SL`; `logicalSliced` in `Devices` | Set `.sliced: "1"` and one memory budget. |
| Physical partition | `<base>.partitioned.<kind>-<profile>` | Non-zero `PT`; `PARTITIONS` in `-o wide` | Set `.partitioned: "1"` and `.partitioned.<kind>-<profile>: "1"`. |

Logical slicing mechanism and slice limits per manufacturer:

| Manufacturer | Enforcer | Compute overcommit | Max slices |
|---|---|---|---|
| NVIDIA, Iluvatar | HAMi-core `libvgpu.so` | Yes | `128` (`100` Iluvatar) |
| AMD | `libvrocm.so` + `HSA_CU_MASK` | Yes | `128` |
| T-Head | `hggc_quota.so` + `hgml_dlsym_hook.so` | Yes | `128` |
| Ascend | vcann-rt `libvruntime.so` | Yes | `63` |
| Cambricon | cnDev sMLU profile | No | `16` |
| MetaX | sysfs `sgpu` subdevice | No | `16` |
| MThreads | Host sGPU kmod | No | `16` |
| Hygon | Host DTK `vdev.conf` | No | `4` |

Biren (`birentech.com/gpu`), Denglin (`denglinai.com/gpu`), Enflame (`enflame.com/gcu`), Intel
(`intel.com/gpu`), and Kunlunxin (`kunlunxin.com/xpu`) support whole-card exclusive and shared modes
only (plus `External` mode), with no `.sliced*` or `.partitioned*` keys.

### Inspecting pools and quota

```bash
kubectl get instancetypes
kubectl -n <namespace> get localqueues
kubectl get clusterqueue <cluster-queue> -o yaml
kubectl get resourceflavors -l resource.gpustack.ai/type=nodes
```

Confirm `InstanceType` `PHASE` is `Active`, `ENTRANCE` exists in your namespace, and `ClusterQueue`
has `spec.stopPolicy: None`, `gpustack-node-devices` in `admissionChecksStrategy`, and
`credits.gpustack.ai/<manufacturer>` (`1,600,000` per card) in `resourceGroups`. If `ClusterQueue`
is on `Hold` (`empty-plan-hold` or `spec.inactive: true`), verify `ResourceFlavor`s and
`gpustack.ai/managed=true` `Node` labels.

### Diagnosing Pending workloads

| Stage | Command | Expected signal | Next action |
|---|---|---|---|
| Webhook refusal | `kubectl apply` or `kubectl -n <ns> get events` | `Forbidden`, `Invalid value`, or `Required value` (no `Pod` created) | Fix manifest against [Request rules](#request-rules) or offered pool profiles. |
| Queued demand | `kubectl -n <ns> describe workload <name>` | `Pod` gated by `kueue.x-k8s.io/admission`; `QuotaReserved=False` | Wait for quota, add `Node`s, or reduce requested resources. |
| Card fragmentation (affinity) | `kubectl -n <ns> describe workload <name>` | `excluded: affinity` despite free aggregate pool credits | Wait for a contiguous card or request a smaller slice. |
| Card fragmentation (check / kubelet) | `kubectl -n <ns> describe workload <name>` | `Evicted` condition names `gpustack-node-devices`, or `Pod` `Failed` (`UnexpectedAdmissionError`) | Inspect `Devices` `remaining` / `allocatedSlices` and `fit.gpustack.ai` labels below; delete failed unqueued `Pod`s. |
| Card claim | `kubectl -n <ns> describe workload <name>` | `Evicted` condition contains `may take only accelerators …` or `is left out because …` | Free the claimed card, or correct the [pool record](#resource-pool-accelerators). |
| Claim on an `External` node | `kubectl -n <ns> describe workload <name>` | `Evicted` condition contains `allocator mode External` | Free or add a `Managed` node, see [Claims on External nodes](#claims-on-external-nodes). |

Read the reason of a held `Workload` in its `Evicted` condition. Kueue resets the message in
*`status.admissionChecks`* at every retry, so the reason shows there only briefly.

```bash
kubectl get devices <node> -o yaml
kubectl get node <node> -o json | jq '.metadata.labels | with_entries(select(.key | contains("fit.gpustack.ai")))'
```

---

**See also** — [NVIDIA MIG Operations](./nvidia-mig.md) (per-GPU MIG setup and capacity accounting) · [Hygon MIG Operations](./hygon-mig.md) (node-wide MIG on Hygon DCUs) · [T-Head MIG Operations](./thead-mig.md) (MIG partitioning on T-Head PPUs) · [Preflight Checks](./preflight.md) (bare-host detection and slicing verification) · [RDMA Operations](../rdma/operations.md) (RDMA endpoint pairing and *NUMA* alignment)

**Next** → [Heterogeneous Devices Walkthrough](../../walkthroughs/devices/scheduling.md) — trace queued accelerator requests on a live cluster.
