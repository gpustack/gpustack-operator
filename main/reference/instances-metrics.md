# Instance Metrics Reference

Evidence: contract. The `instances/<name>/metrics` subresource returns utilization for one `Instance`. The Device
Manager's Prometheus exporter publishes it for every `Instance` on a node. Both use the same
calculation code.

## Contents

- [Subresource](#subresource)
- [Sample](#sample)
- [Scoping and authorization](#scoping-and-authorization)
- [Degradation rules](#degradation-rules)
- [Node exporter](#node-exporter)
- [Metric families](#metric-families)
- [Querying the metrics](#querying-the-metrics)
- [Scraping the exporter](#scraping-the-exporter)
- [Restricting scrape access](#restricting-scrape-access)
- [Limitations](#limitations)

## Subresource

The worker's aggregated API serves a read-only `metrics` subresource per `Instance`:

```bash
kubectl get --raw "/apis/worker.gpustack.ai/v1/namespaces/<ns>/instances/<name>/metrics"
```

One **current sample**, not a history; nothing is stored. CPU, memory and storage are read live
per request; accelerator figures come from the Device Manager's latest sample.

## Sample

`InstanceMetrics` carries the `Instance`'s identity and one `sample`. Every figure is a
**`Total`/`Used` pair**, so a percentage can be computed from the response alone:

The API returns JSON. This YAML representation illustrates the response fields:

```yaml
apiVersion: worker.gpustack.ai/v1
kind: InstanceMetrics
metadata:
  name: example
  namespace: team-a
  uid: <instance-uid>
sample:
  timestamp: <timestamp>  # RFC 3339; CPU, memory and storage measurement time.
  cpuTotalMilliCores: 2000  # Instance CPU limit, milli-cores.
  cpuUsedMilliCores: 500  # Pod CPU usage, milli-cores averaged over the kubelet sample window.
  memoryTotalMiB: 4096  # Instance memory limit, MiB.
  memoryUsedMiB: 1024  # Pod working set, MiB.
  storageTotalMiB: 8192  # Instance ephemeral-storage limit, MiB.
  storageUsedMiB: 128  # Pod writable layers, logs and disk-backed emptyDir, MiB.
  accelerators:  # One entry per allocated accelerator, when available.
    - id: <device-id>
      mode: Exclusive
```

A **total is the `Instance`'s declaration** (the sum of its containers' limits, init containers
excluded) and is always present. A **used figure is a measurement**, and is **absent rather
than zero** when no source could measure it: zero means measured-and-idle.

Memory and storage are in **MiB** throughout: the kubelet measures bytes, the manufacturers'
libraries MiB, so the coarser unit is reported rather than mixed in one response. Byte figures
are **rounded up**: a sub-1 MiB working set reads `1`, never `0`.

An `accelerators[]` entry carries `id`, `mode`, *`memoryTotalMiB`*, *`memoryUsedMiB`*,
*`memoryUtilizationPercent`*, *`coresUtilizationPercent`*, *`temperatureCelsius`*, *`powerUsageWatts`*
and `unhealthy`. Every figure is **the `Instance`'s own**, whatever the allocation did to the card;
see [One entry per grant](#one-entry-per-grant).

Two caveats come with the pairs:

- **A percentage can exceed 100.** An SSH-enabled `Instance` runs `gpustack-sshd` inside `main`
  without extra container limits (and the `stage-ssh-server` `initContainer` is excluded from
  totals), so daemon or session usage counts against what the user declared.
- ***`storageTotalMiB`* is not exactly the eviction point.** Kubernetes counts writable layers,
  logs and disk-backed `emptyDir` toward the `Pod`'s ephemeral-storage limit, but does not enforce
  it on every filesystem layout, counts tmpfs-backed `emptyDir` as memory instead, and can evict
  for node disk pressure independently of any `Pod` limit.

> **Why** there is no `rootfs` figure — an earlier revision reported the containers' writable
> layer alone against the `Instance`'s storage limit, which put two different quantities on the two
> sides of one percentage. The kubelet evicts on the pod-level aggregate, so that aggregate is
> the only numerator the limit can be read against, and it is the one *`storageUsedMiB`* carries.

### One entry per grant

Every mode reports the same fields with the same meaning. An `Instance` holding a whole device
reads the device's own figures, because the device is what it was granted; one holding a **logical
slice** (`Sliced`) or a **hardware partition** (`Partitioned`) reads that share's quota and that
share's usage. So "how much memory is this `Instance` using, and how close is it to its ceiling" is the
same two fields whatever the allocation did, and a consumer never has to know.

```yaml
apiVersion: worker.gpustack.ai/v1
kind: InstanceMetrics
metadata:
  name: example
  namespace: team-a
sample:
  accelerators:
    - id: <device-id>  # Partitioned grants use the partition's own ID, such as a MIG UUID.
      mode: Exclusive  # Exclusive, Shared, Sliced, or Partitioned; also the exporter label.
      memoryTotalMiB: 8192  # Granted memory, MiB: device, slice quota or partition capacity.
      memoryUsedMiB: 1024  # Measured memory held from the grant, MiB.
      memoryUtilizationPercent: 12  # Used over total, percent.
      coresUtilizationPercent: 50  # Usage of this Instance's compute allowance, percent.
      temperatureCelsius: 60  # Whole device temperature, °C.
      powerUsageWatts: 200  # Whole device power, W.
      unhealthy: false  # Whole device health; an unhealthy card affects every share.
```

Utilization is expressed as a percentage. The values can exceed 100 as described below.

> **One entry per grant, not per card.** A card serves one grant in every mode but `Partitioned`,
> where an `Instance` may hold several of its partitions at once (one per container). Each is its own
> entry, keyed by its own `id`, because collapsing them would report one tenant of a card as the card.
> Two *logical* slices of one card cannot be two entries: a slice has no identity of its own, so both
> would carry the parent card's `id`. An `Instance` in that shape reports the card once, with no figures
> of its own.

A **total comes from the allocation** and is present whenever the allocation can state it. A **used
figure is a measurement**, and is **absent rather than zero** when nothing on this node could measure
it. A carved share whose usage could not be measured therefore reports **no usage at all** rather
than the device's, whose figure counts every other tenant on the card.

Before reading a number from an entry, check the following:

- **A used figure may exceed its total, and is not clamped.** It measures the hardware while the
  total is the quota, so an overshoot is an anomaly to investigate (a leaking quota, a floor in the
  quota's unit conversion, or driver accounting overhead), and clamping it would present every
  leaking quota as a perfectly enforced one.
- ***`coresUtilizationPercent`* is against the `Instance`'s own allowance, so it may exceed 100 too.** A
  slice capped at a fifth of a card and saturating that fifth reads `100`, not `20`; one whose shim
  let it burst past its cap reads above `100`, which is the cap not being enforced and exactly what
  clamping would hide.
- **That same denominator makes it coarse under a small cap.** The manufacturers measure the card in
  whole percent, so a 5% cap can only ever yield multiples of 20 here.
- **A partition names and sizes itself.** Its identity and its capacity are read on the partition's
  **own** device handle, so a `1g.10gb` of an H100 reports 9856 MiB (what the driver says) rather
  than the 10240 the profile name rounds to, or an eighth of the card folded out of the allocation's
  units. An idle partition reports `0`, measured, rather than an absence.
- **A partition's compute is its own or it is absent.** It is reported where the vendor answers for
  the partition's handle and absent where none does (the matrix below says which is which), and it
  is never restated against a cap, because a partition makes no compute request to be capped by.

> **Why** the card's own figures are not reported beside the share's — they answer a different
> question ("is this card hot"), and putting both in one entry is what made the earlier revision hard
> to consume: a reader had to know the mode to know which of two places held its own number. The
> card-wide view belongs to a node- or device-scoped surface, not to the per-`Instance` one.

### Data sources

- CPU / memory / storage: the kubelet's stats summary, read through the API-server node
  proxy (`/api/v1/nodes/<node>/proxy/stats/summary`); no Prometheus or metrics-server needed. The
  caller therefore needs `nodes/proxy`, which the worker's and Device Manager's bindings already
  carry.
- One read per node, not per `Instance`: a node's summary is cached for the caller's freshness
  bound (15 s for the subresource) and concurrent readers of one node share a single in-flight
  read, so a console polling many `Instance`s of a node still costs the kubelet one request. The
  exporter below reads afresh instead: it already samples on a period, and a cache on top of a
  fixed cadence only serves the previous round back.
- CPU / memory fallback: if that read fails, or the kubelet does not know the `Pod` yet,
  `metrics.k8s.io` answers where a metrics-server is deployed. It has no storage figures, so
  *`storageUsedMiB`* is absent; an entry predating the `Pod` is rejected.
- Accelerator figures: the node's Device Manager samples the manufacturer's libraries every
  monitor period (default 15 s) and serves only the latest snapshot at `/monitor/snapshot`; one
  older than three periods is dropped as a failing monitor. A Device Manager holds only its own
  manufacturer's accelerators, so an allocation spanning two is read from both, never
  substituted. Only accelerators in the `Pod`'s allocation annotation are returned.

### Manufacturer capabilities

A carved share's usage exists only where the manufacturer's own library answers a **per-process**
query. So the totals are available on every backend that can carve a share, while the measurements
depend on the vendor API and the available hardware validation.

| Manufacturer | *`memoryUsedMiB`* | *`coresUtilizationPercent`* | On hardware |
|---|---|---|---|
| NVIDIA | Yes | Yes logical · Driver-dependent MIG partition | Yes logical · Yes MIG partition |
| AMD | Yes | Driver-dependent | Yes |
| T-Head | Yes | Yes logical · Driver-dependent MIG partition | Yes logical · — MIG partition |
| Ascend | Yes | — | Yes |
| Hygon | Yes | Driver-dependent logical · Yes MIG partition | Yes logical · Yes MIG partition |
| Cambricon | Yes | Yes | — |
| Iluvatar | Yes | — | — |
| Metax | Yes | — | Yes |

- **A `—` in one of the first two columns is a capability, not a fault.** The vendor's library
  offers no entry point for that figure on that backend, so the field is permanently absent there and
  the [capability gauge](#metric-families) says `unsupported` rather than leaving it unexplained.
  Ascend is the sharpest case: its per-vNPU compute is not reachable from either published header, so
  its partitioned NPUs report memory alone.
- **Driver-dependent means the entry point exists and your hardware decides.** AMD and Hygon read compute from
  `cu_occupancy`, which a GFX revision may not measure at all: an RDNA3 GPU returned the invalidation
  sentinel for every process while reporting memory normally. The figure is then absent per process,
  with its reason, and the memory beside it is unaffected. It is never a zero, because a zero would
  read as idle.
- **The last column is about evidence, not code.** Every backend is covered by unit tests over
  recorded vendor payloads; the ones marked `—` have never been run against a driver, because the
  project has no such card. Read their figures as untested rather than as wrong.
- On Hygon, memory was cross-checked against other tools and compute could not be. On a BW
  card (gfx936, DTK 25.04) holding a quarter-card slice, the reported *`memoryUsedMiB`* was 4236,
  the same figure the vendor's `hy-smi --showpids` and the kernel's `vram_<gpuid>` reported for
  that same process: three sources, one number.
- **The vendor's own tool publishes no per-process compute figure**, so compute gets one comparison
  where memory got two: `hy-smi --showpids` prints VRAM and SDMA only. The kernel's `cu_occupancy`
  does publish one, and it read a steady 10 while the 44 reported here implies the library measured
  11; the cap-relative restatement above turns 11 into `ceil(11 × 100 / 25) = 44` for a 25% slice,
  where 10 would give 40. The one comparison available therefore disagrees by one, with no third
  source to settle it.
- **What the run does settle is that the figure follows the work.** It read 0 while the process
  merely held its allocation, 44 once that same process ran a kernel, and board power moved from
  93 W to 223 W with it. Read it as a measurement of the right quantity rather than as the
  kernel's own number.
- **NVIDIA and T-Head measure MIG partition compute via GPM `SM_UTIL`.** Both backends run a
  single batched, rolling-sample GPM pass per monitor tick and reuse it across node-level
  `gpustack_accelerator_partition_cores_utilization_percent`, per-`Instance`
  `gpustack_instance_accelerator_cores_utilization_percent`, and `instances/<name>/metrics`. Where
  the host NVML or HGML driver lacks GPM support or denies permission, partition compute degrades
  gracefully to `unsupported` or `permission` while partition memory continues reporting.
- **Whole-card compute skips GPM.** On NVIDIA, T-Head, and Iluvatar, physical cards read
  `GetUtilizationRates().gpu` directly with zero GPM sleep. On MIG-enabled NVIDIA and T-Head cards,
  whole-card compute is skipped (`migEnabled: true`, `coresUtilization: 0` in the monitor snapshot)
  and `gpustack_accelerator_cores_utilization_percent` is omitted from Prometheus so fleet averages
  never include synthetic zeros.
- **Hygon also measures a partition's compute**, and it does so on the partition's
  own handle rather than through GPM or card-wide process attribution: an instance running a kernel
  read 85% while its idle siblings on the same card read 0. That is why its
  *`coresUtilizationPercent`* stays `Yes` under partitioning while its logical column remains
  hardware-dependent; the two come from different entry points, and the partition's does not go
  through `cu_occupancy`.
- On MetaX, memory was cross-checked against the vendor's own tool. A MACA sample process
  holding an allocation on a C600-A read *`memoryUsedMiB`* 16 here, the same figure the vendor's
  `mx-smi --show-process` reported for that PID. Compute has no second source to check against:
  MXSML serves no per-process utilization query at all, the same gap Ascend's compute has, so
  *`coresUtilizationPercent`* reports `unsupported` rather than a number nobody measured.
- **The MetaX row's `Yes` rests on the adapter read alone.** That host ran no Device Manager, so the
  scheduled-`Instance` path (subresource, exporter, `/monitor/snapshot`) and the capability gauge
  through a running exporter were not exercised.
- **A partition is addressed by the identifier its allocation recorded**, and by nothing else, on
  every partitioning manufacturer. The alternative is translating the recorded profile name back into
  a driver profile id, which walks the vendor's whole profile catalog (17 ids on NVIDIA, 85 on
  T-Head) on every card of every monitor period. A partition allocated by a Device Manager older
  than that field therefore reports an absence with a reason until its `Pod` is allocated again; the
  parent card's figures are every tenant's, so reporting them as this `Instance`'s would be worse.

### Reasons for absent figures

An absent figure always has a reason, and the reason is discoverable: on the exporter's
[capability gauge](#metric-families) and in the Device Manager's log under
`instance-accelerator-metrics`. The entry itself carries no reason field, which keeps the response
minimal.

The device's own query decides most of it:

| Reason | Meaning |
|---|---|
| `unsupported` | the library serves no such query on this backend — permanent |
| `permission` | the driver refused the query to the Device Manager's user |
| `transient_driver_error` | the query failed this pass; the next one tries again |
| `truncated` | the driver reported more rows than the read accepted; a partial list is never published as a complete one |
| `invalid_data` | the vendor's own rows contradict the card — a figure above its physical capacity |
| `bounded` | the node's records exceeded the snapshot's size bound, so this device's were dropped whole |
| `version_skew` | the Device Manager predates this consumer's schema, so its section cannot be read as what it is |

The rest is attribution. The vendor libraries report **host** process ids, which the Device Manager
maps to a `Pod` and container through `/proc/<pid>/cgroup`. A row it cannot place (a process that
exited mid-read, a host process, a mediating daemon, a `Pod` the node's index does not carry) makes
every figure of **that whole device** absent for that sample, with `no_pod_component`, `mediated`,
`unknown_pod`, `exited` or one of their siblings as the reason.

> **Why** one unplaceable row costs the whole device rather than only itself — dropping the row would
> publish a partial sum as a complete one, and if the dropped row was the `Instance`'s only process, it
> would publish a plausible measured zero. A number that is quietly wrong is worse than no number.

## Scoping and authorization

- Only the named `Instance`'s data is returned: the backing `Pod` matches by name, namespace and the
  `app.kubernetes.io/part-of` UID label, kubelet entries by `Pod` UID; a deleted-and-recreated
  `Instance` never reads its previous incarnation's figures.
- Callers need `get` on the `instances/metrics` subresource in group `worker.gpustack.ai`; `get
  instances` alone does not grant it. The worker's calls are covered by its existing binding.

## Degradation rules

- An `Instance` **none of whose containers has ever started** → `200` with its declared totals and
  every measurement zero. Unscheduled, no `Pod` rendered yet, stopped, or holding only a previous
  incarnation's `Pod` are all this same state: nothing has run, so nothing has been used, and that is
  an answer rather than a failure. It replaces the `503` responses this surface used to return, so a
  console needs no branch for an `Instance` that is merely starting up or stopped.
- The gate is **"has started", not "is ready"**. A `Pod` can be running with a failing readiness
  probe, an unready sidecar, or a termination already begun while its main container still holds
  accelerator memory; reporting zero for that would fabricate an idle measurement. Every trace a
  container leaves opens the gate: a restart, a previous termination, an init or ephemeral container.
- Kubelet unreachable and no metrics-server → `503 ServiceUnavailable`, the message naming which
  source failed and how, so "not served here" is never confused with "returned an error". This is the
  one condition still served as unavailable: something did start, so its usage is a measurement, and
  no source could take it.
- Device Manager unreachable, no Ready Device Manager `Pod` for the allocated manufacturer, or a
  stale snapshot → the sample still returns CPU/memory/storage, `accelerators` simply absent; the
  worker logs the reason under `instance-metrics`.

## Node exporter

Every Device Manager publishes the `Instance`s of **its own node** as Prometheus gauges on the
`/metrics` route of its secure port (`32443` by default, HTTPS):

```bash
TOKEN="$(kubectl -n gpustack-system create token gpustack-operator-worker)"
kubectl exec -n gpustack-system <device-manager-pod> -- \
  curl -sk -H "Authorization: Bearer ${TOKEN}" https://127.0.0.1:32443/metrics \
  | grep gpustack_instance_
```

The figures are sampled by a **background loop on the monitor period**, never at scrape time: a
scrape must not perform I/O it can block or fail on, and the kubelet's summary is cached on
roughly the same cadence anyway, so scrape-time reads would buy no freshness. A scrape reads
memory only.

These rules determine which series exist:

- **One exporter per node.** A node carrying two vendors runs two Device Managers, and both see
  all of its `Instance`s. The manufacturer sorting first among the node's **Ready** Device Manager
  `Pod`s publishes the pod-level families; the others publish none. The role hands over by itself
  when that `Pod` stops being Ready, with no lease and no shared state.
- **Every Device Manager publishes its own accelerators.** Device IDs are disjoint across
  manufacturers, so the accelerator families never collide and are not subject to the rule above.
- **A node with no accelerators has no series here.** It runs no Device Manager, so its `Instance`s
  appear on this surface at all only once one is rolled out; the subresource still answers for
  them. This is the exporter's one gap, and it is deliberate: the exporter lives where the
  accelerators are.

The collector reports on itself, so a degraded exporter is visible in Prometheus rather than only
in a log:

| Family | Labels | Meaning |
|---|---|---|
| `gpustack_instance_metrics_collector_success` | `source="kubelet"`, `source="snapshot"` | whether that source's last sampling round succeeded |
| `gpustack_instance_metrics_collector_duration_seconds` | `source="kubelet"` | how long the last poll took, whether it succeeded or not |

One failed source never blanks the other. A round whose kubelet read failed still publishes the
accelerator families and the declared totals: the allocations come from the `Pod` and the readings
from the monitor loop, neither of which the kubelet touches. Only the measured pod-level figures
go absent, beside `success{source="kubelet"} 0`.

What such a round never does is carry the previous one's measurements forward: reporting the
figures of several periods ago as current is worse than reporting none.

A round that failed outright publishes its verdict and **no figures at all**. Without a successful
round the exporter has no list of this node's `Instance`s, and every family here is labelled by one.

## Metric families

`Pod`-level families carry `namespace`, `instance_name`, `instance_uid` and `node`. Accelerator
families carry those plus `id`, `index`, `manufacturer` and `mode` — `index` being the ordinal the
manufacturer's own tools name the device by, so a figure here lines up with what `nvidia-smi` or
`rocm-smi` shows on the host. All are gauges.

| Family | Unit | Sample field |
|---|---|---|
| `gpustack_instance_cpu_total_millicores` | milli-cores | *`cpuTotalMilliCores`* |
| `gpustack_instance_cpu_used_millicores` | milli-cores | *`cpuUsedMilliCores`* |
| `gpustack_instance_memory_total_mib` | MiB | *`memoryTotalMiB`* |
| `gpustack_instance_memory_used_mib` | MiB | *`memoryUsedMiB`* |
| `gpustack_instance_storage_total_mib` | MiB | *`storageTotalMiB`* |
| `gpustack_instance_storage_used_mib` | MiB | *`storageUsedMiB`* |
| `gpustack_instance_accelerator_memory_total_mib` | MiB | *`accelerators[].memoryTotalMiB`* |
| `gpustack_instance_accelerator_memory_used_mib` | MiB | *`accelerators[].memoryUsedMiB`* |
| `gpustack_instance_accelerator_memory_utilization_percent` | 0–100 | *`accelerators[].memoryUtilizationPercent`* |
| `gpustack_instance_accelerator_cores_utilization_percent` | 0–100 | *`accelerators[].coresUtilizationPercent`* |
| `gpustack_instance_accelerator_temperature_celsius` | °C | *`accelerators[].temperatureCelsius`* |
| `gpustack_instance_accelerator_power_usage_watts` | W | *`accelerators[].powerUsageWatts`* |
| `gpustack_instance_accelerator_unhealthy` | 0 or 1 | *`accelerators[].unhealthy`* |

An unmeasured `used` figure is **not published**, exactly as it is absent from the sample. A `total`
is published whenever the allocation can state it.

One more family explains the absences, and is the only one here that carries **no `Instance` labels**:

| Family | Labels | Meaning |
|---|---|---|
| `gpustack_accelerator_process_capability` | `node`, `manufacturer`, `id`, `entry_point`, *`reason`* | whether the per-process query answered on this node's driver, `1` or `0` |

`entry_point` is `memory` or `cores`, because a driver commonly serves process memory while refusing
process utilization; *`reason`* is empty when the query answered and otherwise one of the
[reasons above](#reasons-for-absent-figures). It is a property of the node's driver and one of its
cards rather than of any tenant, so two `Instance`s sharing a card have one answer between them;
giving it `Instance` labels would publish that one answer twice.

> **Why** an absent measurement publishes no sample at all rather than a zero — a Prometheus gauge
> cannot say "unknown", and a zero would read as idle. `rate()` and `avg_over_time()` over a series
> that disappears are honest about the gap; over a fabricated zero they are not.

### Node accelerator families

<!-- Keep synchronized with pkg/devicemanager/exporter/collector.go. -->

Every Device Manager also publishes node-level gauges for physical accelerators and live NVIDIA or
T-Head MIG partitions independently of whether any `Instance` runs on the `Node`:

| Family | Labels | Unit / Meaning | Omission rule |
|---|---|---|---|
| `gpustack_accelerator_memory_total_mib` | `node`, `manufacturer`, `id`, `index`, `model`, `mig_enabled` | MiB | Always published per card |
| `gpustack_accelerator_memory_used_mib` | `node`, `manufacturer`, `id`, `index`, `model`, `mig_enabled` | MiB | Always published per card |
| `gpustack_accelerator_memory_utilization_percent` | `node`, `manufacturer`, `id`, `index`, `model`, `mig_enabled` | 0–100 | Always published per card |
| `gpustack_accelerator_cores_utilization_percent` | `node`, `manufacturer`, `id`, `index`, `model`, `mig_enabled` | 0–100 | Omitted when `mig_enabled="true"` |
| `gpustack_accelerator_temperature_celsius` | `node`, `manufacturer`, `id`, `index`, `model`, `mig_enabled` | °C | Always published per card |
| `gpustack_accelerator_power_usage_watts` | `node`, `manufacturer`, `id`, `index`, `model`, `mig_enabled` | W | Always published per card |
| `gpustack_accelerator_unhealthy` | `node`, `manufacturer`, `id`, `index`, `model`, `mig_enabled` | 0 or 1 | Always published per card |
| `gpustack_accelerator_partition_memory_total_mib` | `node`, `manufacturer`, `parent_id`, `index`, `id`, `gpu_instance_id`, `model` | MiB | Always published per live partition |
| `gpustack_accelerator_partition_memory_used_mib` | `node`, `manufacturer`, `parent_id`, `index`, `id`, `gpu_instance_id`, `model` | MiB | Always published per live partition |
| `gpustack_accelerator_partition_memory_utilization_percent` | `node`, `manufacturer`, `parent_id`, `index`, `id`, `gpu_instance_id`, `model` | 0–100 | Always published per live partition |
| `gpustack_accelerator_partition_cores_utilization_percent` | `node`, `manufacturer`, `parent_id`, `index`, `id`, `gpu_instance_id`, `model` | 0–100 | Omitted when unmeasured (e.g., GPM unsupported) |
| `gpustack_accelerator_partition_temperature_celsius` | `node`, `manufacturer`, `parent_id`, `index`, `id`, `gpu_instance_id`, `model` | °C | Parent card temperature |
| `gpustack_accelerator_partition_power_usage_watts` | `node`, `manufacturer`, `parent_id`, `index`, `id`, `gpu_instance_id`, `model` | W | Parent card power draw |
| `gpustack_accelerator_partition_unhealthy` | `node`, `manufacturer`, `parent_id`, `index`, `id`, `gpu_instance_id`, `model` | 0 or 1 | Parent card health |

See [Observability](../docs/operate/observability/index.md) for the standalone Prometheus/Grafana stack,
external scrape jobs, and the `GPUStack Heterogeneous Devices` and `GPUStack GPU Instances`
dashboards.

The `Instance` is labeled `instance_name`, **not `instance`**: Prometheus attaches its own
`instance` target label, and under the default `honor_labels: false` a colliding exposed label is
renamed to `exported_instance`, so a query grouping by `instance` would silently group by scrape
target.

> **Why** the units are `_mib`, `_millicores` and `_percent` rather than Prometheus's base-unit
> idiom (bytes, cores, ratios) — they mirror the API fields above one for one, so the two
> surfaces reporting the same figure can never disagree by a rounding step. The unit is in every
> name, so nothing is ambiguous, only unidiomatic.

## Querying the metrics

"What is this `Instance` using" is **one metric name**, in every mode:

```promql
gpustack_instance_accelerator_memory_used_mib
gpustack_instance_accelerator_cores_utilization_percent
```

and "how close is it to its ceiling" uses the utilization percentage:

```promql
gpustack_instance_accelerator_memory_utilization_percent
```

Nothing branches on how the `Instance` holds the card. `mode` is there to **group or filter** by, not
to choose a metric with:

```promql
# The busiest logical slices on the fleet.
topk(10, gpustack_instance_accelerator_cores_utilization_percent{mode="Sliced"})

# Slices whose compute cap is not being enforced.
gpustack_instance_accelerator_cores_utilization_percent{mode="Sliced"} > 100
```

`Shared` is the one mode with no quota to read a ceiling against: the device is granted whole to
several holders with nothing dividing it, so its entry reports the device's own figures and
*`memoryUtilizationPercent`* is a share of the device rather than of anything that `Instance` was
promised.

> **Why** `mode` is a label rather than a family of its own — every series in these families is one
> quantity, "what this `Instance` was granted and is using", so a label partitions it correctly and
> `sum by (mode)` is meaningful. Splitting into `…_slice_*` families was the earlier revision's
> mistake: it made the metric name depend on the allocation, so every dashboard needed a fallback
> and every `sum()` risked counting a carved `Instance` twice.

## Scraping the exporter

The Device Manager `Service` carries the conventional annotations: `prometheus.io/scrape`,
`prometheus.io/port` (the **secure port**, not the `Service`'s 443), `prometheus.io/path` and
`prometheus.io/scheme`. An annotation-driven configuration needs nothing per cluster:

```yaml
scrape_configs:
  - job_name: gpustack-instances
    kubernetes_sd_configs:
      - role: endpoints
        namespaces:
          names:
            - gpustack-system
    authorization:
      type: Bearer
      credentials_file: /var/run/secrets/kubernetes.io/serviceaccount/token
    # The serving certificate is self-signed unless the Device Manager is given --cert-dir,
    # so either skip verification or supply that CA here.
    tls_config:
      insecure_skip_verify: true
    relabel_configs:
      - source_labels:
          - __meta_kubernetes_service_annotation_prometheus_io_scrape
        action: keep
        regex: "true"
      - source_labels:
          - __meta_kubernetes_service_annotation_prometheus_io_scheme
        target_label: __scheme__
        regex: (https?)
      - source_labels:
          - __meta_kubernetes_service_annotation_prometheus_io_path
        target_label: __metrics_path__
        regex: (.+)
      - source_labels:
          - __address__
          - __meta_kubernetes_service_annotation_prometheus_io_port
        target_label: __address__
        regex: ([^:]+)(?::\d+)?;(\d+)
        replacement: $1:$2
```

Three things are worth knowing before adapting it:

- **Bind the scraper `ServiceAccount` to `<fullname>-metrics-reader`.** `/metrics` enforces
  Kubernetes `TokenReview` and `SubjectAccessReview` (`nonResourceURLs: ["/metrics"]`, verb `get`);
  bind the Prometheus `ServiceAccount` to `<fullname>-metrics-reader`.
- **Leave `honor_labels` at its default.** The exposed label set is chosen to avoid the target
  labels; turning it on would let a series overwrite `instance` or `job`.
- **Scrape endpoints, not the `Service`.** `role: endpoints` yields one target per Device Manager
  `Pod`, which is what the per-node series need; a `Service`-level scrape would land on one `Pod` at
  random per request, since the `Service` load-balances across every node's Device Managers.

## Restricting scrape access

`/metrics` enforces Kubernetes `TokenReview` authentication and `SubjectAccessReview`
authorization (`nonResourceURLs: ["/metrics"]`, verb `get`), granted via the chart's
`<fullname>-metrics-reader` `ClusterRole`. For defense-in-depth network isolation on port 32443,
the chart also ships an opt-in `NetworkPolicy`:

```yaml
deviceManager:
  networkPolicy:
    enabled: true
    scrapers:
      - namespaceSelector:
          matchLabels:
            kubernetes.io/metadata.name: monitoring
```

It selects every manufacturer's Device Manager `DaemonSet`, is `Ingress`-only, and admits the
worker plus each `scrapers` peer on the secure port. **The default is `false`**, so an upgrade
changes no existing behaviour; enabling it is recommended on a multi-tenant cluster.

These properties determine whether it does what you expect:

- **It guards a port, not a route.** `NetworkPolicy` is L3/L4, and `/metrics`, `/monitor/snapshot`,
  `/readyz`, `/livez` and `/debug/*` all share 32443, so admitting a scraper admits it to the
  snapshot too. Since per-slice reporting landed, the snapshot carries **more** than `/metrics` does:
  one record per (`Pod` UID, container, device) for every carved share on the node, plus the
  diagnostics behind each figure.

  It carries no process ids (those never leave the producer) but it does name which `Pod` holds
  which share of which card. Enabling the policy is recommended on a multi-tenant cluster for that
  reason, and the recommendation is stronger than it was before this surface existed.
- **It has no peer for "the node".** `ingress.from` accepts only `podSelector`,
  `namespaceSelector` and `ipBlock`, while the kubelet's probes come from the node's host network
  namespace, and upstream leaves node-to-pod traffic implementation-defined.

  Verified end to end on a cluster whose CNI enforces `NetworkPolicy`: a `Pod` matching no peer was
  refused on the secure port, the worker's and a configured scraper's peers were admitted, and
  the Device Manager stayed Ready across its readiness and liveness probes without a restart.
  That CNI exempts the kubelet.
- **On a CNI that does not exempt it, admit the nodes yourself.** The Device Manager probes
  are HTTP GETs on 32443, so a policy that cuts them takes every Device Manager NotReady. Put the
  node address range in `extraIngress`, whose rules are appended verbatim:

  ```bash
  kubectl get nodes -o jsonpath='{range .items[*]}{.status.addresses[?(@.type=="InternalIP")].address}{"\n"}{end}'
  ```

A CNI that does not implement `NetworkPolicy` at all makes the object inert rather than an error:
it is accepted and never enforced, so the port stays open.

## Limitations

- **No history.** Both surfaces report the current sample; charting means polling.
- **A shared allocation has no ceiling to report.** `Shared` hands a whole card to several `Instance`s
  with no per-`Instance` quota, so its entry reports the card's own figures and its utilization is a
  share of the card rather than of anything that `Instance` was promised.
- **An accelerator two containers of one `Pod` were separately granted reports no figures of its own.**
  One `accelerators[]` entry cannot hold two grants, and picking one or summing them would report a
  quota nobody was granted; the card's temperature, power and health still publish.
- **An `Instance` on a node with no accelerators has no accelerator series on the exporter** — the
  exporter lives where the accelerators are. The subresource still answers for it, and for a
  stopped `Instance`: the exporter publishes nothing at all for one, rather than a row of zeros.
- **`Pod`-IP networking.** The worker dials the Device Manager `Pod` directly with TLS verification
  skipped, accepted for the self-signed serving certificate. Neither surface is reachable from an
  out-of-cluster worker.

---

**See also** — [Observability](../docs/operate/observability/index.md) (dashboards, standalone stack, and external scraping) · [Architecture](../docs/getting-started/architecture/index.md) · [Device
Discovery](devices-discovery.md) for how the Device Manager samples accelerators ·
[Internals](https://github.com/gpustack/gpustack-operator/blob/1134a0e5d604102ca47c4c3b42defb0bae5ae16d/docs/contribute/internals.md) for the Device Manager's subcommands and flags.
