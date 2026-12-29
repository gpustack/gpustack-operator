# Network Topology

Evidence: contract. The Device Manager records a node's network interfaces and accelerator fabric in `Devices`. It
checks *remote direct memory access (RDMA)* links before publishing the labels and resource keys used for scheduling.

## Contents

- [Interface inventory](#interface-inventory)
- [pciRootId and pciSwitches](#pcirootid-and-pciswitches)
- [RDMA link check](#rdma-link-check)
- [RDMA node labels](#rdma-node-labels)
- [RDMA resource keys](#rdma-resource-keys)
- [Allocation response](#allocation-response)
- [Scale-up fabric](#scale-up-fabric)
- [Single-node accelerator topology](#single-node-accelerator-topology)
- [RDMA port counters](#rdma-port-counters)
- [Topology subresource and CLI](#topology-subresource-and-cli)
- [Inspecting the record](#inspecting-the-record)

## Interface inventory

`Devices.spec.interfaces` holds one entry per kernel interface: its bus, PCI coordinates, *non-uniform memory access (NUMA)* and
CPU affinity, MTU, whether it is up, whether it is virtual, the *RDMA* device bound to it if any, and
its *single-root I/O virtualization (SR-IOV)* virtual functions **nested under their physical function** so one card appears once.

**Enumeration starts at the interface.** `/sys/class/net` is the list, and each interface's PCI
device is resolved as an *attribute* of it. Walking the bus and correlating back cannot see an
interface that is not a PCI device at all, and that is the case the inventory most needs: on some
accelerator platforms the *RDMA*-capable port is not on the bus.

Such an interface reports its own bus in `bus` and leaves every PCI field empty, so the absence
reads as a **kind** of interface rather than as a failed lookup.

The Device Manager also discovers verbs *host channel adapters (HCAs)* from
`/sys/class/infiniband`, independently of `/sys/class/net`, recognizing both PCI functions and
UnifiedBus (*UB*) Host RoCE DPUs (such as Huawei HiNIC5 `hrn5_*` under `/sys/bus/ub/devices`, whose
`AllocationUnit` records the UB bus ID while `PciBusID` stays empty).

On-die UB/URMA scale-up interconnects (`/dev/ummu`, `/dev/uburma`, `topology.fabric`) expose no
`/sys/class/infiniband` entries and stay outside `device.gpustack.ai/rdma*`. The local *RDMA*
snapshot includes GPUStack-owned PFs and *SR-IOV* VFs even without an IPoIB or Ethernet netdev,
supplementing allocation without adding synthetic netdevs to *`Devices.spec.interfaces`*.

Both whole-function (`Exclusive`/`Shared`) and *SR-IOV* VF (`Partitioned`) endpoints use
colon-delimited HCA-keyed token IDs (`<hca>:<hca>:<index>`, such as `hrn5_0:hrn5_0:0000` or
`mlx5_0:mlx5_0:0000`). Multiple netdevs bound to one HCA deduplicate into one endpoint with
deterministic link-health precedence (`OK > Unverified/nil > Failed`).

Moving a netdev out of the host netns (for example, via external `ub-host-device-cni` in static
`NetworkAttachmentDefinition` mode) preserves the exact token ID without flipping or
double-allocating. Externally owned devices, such as `efa`, remain outside GPUStack allocation.

**Every sysfs read is capped, and its resolved path is validated.** A sysfs path is a chain of
symlinks, so a read resolves the chain and then checks where it lands: a path that ends outside the
tree root is refused, and one attribute read is capped at 64 KiB.

A failure to enumerate is **not** an empty inventory. An empty list would claim the node has no
interfaces, which a failed read cannot support, so the recorded list is kept and the failure is
logged at `Error`. A pass that enumerated and found none *does* write the empty list.

> **Why the published list is sorted** — the detector decides whether to write by comparing against
> the live object, and sysfs directory order is not guaranteed stable. An unsorted list would
> compare unequal on passes where nothing changed and issue an API write on every pass, forever,
> with correct data in the object the whole time.

## pciRootId and pciSwitches

`DeviceTopology.pciRootId` holds the **address of the outermost PCI bridge** above the device. The
name suggests the root complex; the field is not that. Code that reads it as the root complex claims
a closeness nothing measured.

*`pciSwitches`* is the full upstream bridge path, innermost first. Two devices sharing the whole path
sit behind the same switch, which is strictly tighter than sharing the outermost bridge. The two
fields answer different questions and are never read as the same claim.

> **Why one implementation, not two** — the interface side and all nine accelerator detectors derive
> these coordinates from the same walk. The values are only useful when they compare **equal**
> across the two sides, so sharing the code makes them identical by construction rather than by
> discipline.

## RDMA link check

`rdma: true` says an *RDMA* device is bound. It does not say the link works, and on real hardware the
two differ: a port can be fully configured, with an address and a gateway, while its link is down.

Each *RDMA* device's ports are read for their transport state and their physical link state:

| State | Meaning | Usable |
|---|---|---|
| `OK` | some port is active with the physical link up | yes |
| `Unverified` | the check ran and could not establish an answer | yes, and the reason says why |
| `Failed` | every port was read and none carried the link | **no** |

A port's state is read as the whole enum name, not as a substring: `ACTIVE_DEFER` is a port that
lost its link and is not carrying traffic, so accepting it as `ACTIVE` would publish the label over
a link nothing can use.

The Device Manager sets `rdma.capable` when at least one interface or virtual function is usable.
An endpoint is usable when its verdict is anything other than `Failed`. When there is no verdict,
the Device Manager checks whether an *RDMA* device is bound.

So an explicit verdict wins over the `rdma` flag in both directions. A record from an unreadable
tree says `rdma: false` and carries an `Unverified` verdict, and the node still counts as usable. A
bound device whose verdict is `Failed` does not. The key disappears only from a node where every
endpoint is unusable, which is stricter than "every bound interface reports `Failed`".

Software *RDMA* is recognized by name. Soft-RoCE (`rxe`) binds an *RDMA* device to an ordinary
netdev, which can be a bond or a plain NIC, and that device has no PCI address. Each of its
ports names the netdevs it serves. When the *PCI* lookup finds no device and reads the whole tree, the
Device Manager matches the interface's own name against those tables. A match gets `rdma: true`,
`rdmaSoftware: true` and a verdict read from that port alone.

Its `rdmaDevice` stays empty on purpose. The software device is advertised under its own name, so
naming it on the interface would move an allocation's identity when the bond's address table
empties. A bond or *VLAN* on a hardware *RoCE* adapter is named by the adapter's port too and is not
matched: only devices without a PCI address take part, so the adapter is never advertised twice.

iWARP (`siw`) names no netdev this way, so a `siw` interface gets no record, no verdict and no label.

An externally owned device is labeled on ownership evidence alone. The AWS EFA driver's device
sits on a *PCI* function with no netdev, so no interface record names it and it contributes no
endpoint. The Device Manager still records the device in its verbs inventory and sets
`rdma.external=true`, the one *RDMA* label such a node can carry.

A node with a broken NIC beside a working one keeps the label, because it can still serve an *RDMA*
workload. Withholding there would let an unplugged second card take a working node out of
scheduling, the same error as withholding on an unreadable file. A node label says nothing about
individual interfaces, so a consumer that needs to know which one is broken reads `Devices`.

An *RDMA* device bound to an *SR-IOV* virtual function counts the same way. A VF is nested under its
physical function rather than listed at top level, so a node whose only *RDMA* devices are VFs would
otherwise report none.

A VF is its own PCI function with its own address. What it shares with the parent is the upstream
bridge path, which is what the distance is computed from, so inheriting the parent's *`pciRootId`*
and *`pciSwitches`* claims nothing extra. Its *NUMA* node is its own, and is published as such.

**`Failed` is never reached from a file that could not be read.** One unreadable port beside several
down ones leaves "all ports are down" unestablished, so that mixture is `Unverified`. An inability
to ask must not read as an answer of no, because withholding the label removes the node from
scheduling.

A `Failed` result carries the port values verbatim and the time the failure was first seen, stable
for as long as it persists so an operator can answer "how long has this been broken?". That time is
merged from what is already recorded before the inventory is compared; taking the clock each pass
would make the comparison never match and rewrite the object forever.

The check is not per-manufacturer: it reads the *RDMA* subsystem's own port attributes, so it applies
to every *RDMA* device there is. `preflight` runs this same pass rather than reimplementing it, which
makes the two readings interpret the host identically. The readings are not identical to each other,
since `preflight` reads sysfs when it is invoked and the published record is as old as the last pass
that had a reason to run. See [Preflight Checks](../docs/modules/devices/preflight/index.md).

## RDMA node labels

| Label | Value | Selectable |
|---|---|---|
| `feature.gpustack.ai/rdma.capable` | `true` | **yes** — the link gate, for a nodeSelector or affinity you write |
| `feature.gpustack.ai/rdma.count` | positive integer count of distinct usable whole-function *RDMA* HCAs across `interfaces` and host verbs `devices` (excluding *SR-IOV*-partitioned PFs/VFs, external devices, and failed links; omitted at `0`) | **yes** — used with `Gt` (`> N-1`) to pin multi-interface `device.gpustack.ai/rdma.shared` requests to nodes with enough HCAs |
| `feature.gpustack.ai/rdma.software` | `true` when every usable *RDMA* endpoint is software-carried | **yes** — to keep a hardware pool off software *RDMA*, for a nodeSelector or affinity you write |
| `feature.gpustack.ai/rdma.external` | `true` when the node has an *RDMA* device under another owner's allocation, one GPUStack never allocates | no — informational |
| `feature.gpustack.ai/rdma.distance` | the closest bus distance any accelerator has to an *RDMA*-capable interface | no — informational |
| `feature.gpustack.ai/rdma.numa` | the *NUMA* nodes carrying one, joined with `_` | no — informational |

No operator-generated `ResourceFlavor` pins any of these keys (Kueue caps
`ResourceFlavor.spec.nodeLabels` at 8 keys): withholding `rdma.capable` removes a node only from
workloads selecting it, and `rdma.count` is enforced by `kube-scheduler` (and DaemonSet scheduling)
rather than Kueue flavor assignment. None of the keys verifies inter-node traffic; see
[Fabric check between nodes](../docs/modules/rdma/operations/index.md#fabric-check-between-nodes).

`rdma.software` means software ONLY. A node with a usable hardware adapter beside a software device
does not carry it, and a node with no usable endpoint carries neither key. A software-carried
endpoint contributes to neither informational key: the *PCI* coordinates it may have are its
netdev's, and they place no *RDMA* hardware an accelerator can sit near.

`rdma.external` answers a different question from `rdma.software`: that key says the *RDMA* GPUStack
hands out on this node is software, this one says there is *RDMA* here GPUStack never allocates. Both
can be true — an EFA device beside a software one publishes `capable`, `software` and `external`,
because hiding the software fact on the strength of an unallocatable device would send a workload
that needs hardware *RDMA* to a node whose only allocatable *RDMA* is software.

An EFA-only node carries `rdma.external` alone, with no `capable`: the key needs no usable
interface, and it never changes the other four.

Only the gate key is unconditional. **`rdma.distance` is omitted on a node with no accelerator**,
because a distance is a statement about a pair and a node with no accelerator gives the label no pair
to measure; the key is absent, not unknown. **`rdma.numa` is omitted when the kernel gave no
affinity** for any capable interface: publishing a member nobody read would assert a *NUMA* node, and
normalising the blank to `0` would assert the one the kernel declined to give.

The distance vocabulary is the product's existing one: `SELF` `LINK` `PIX` `PXB` `PHB` `NODE`
`SYS` `UNK`, smaller being closer. Three of its levels are never produced from bus coordinates:
`LINK` is not derivable from a bus reading at all, `SELF` would mean an accelerator is the same
device as a NIC, and `PHB` cannot be told from `NODE` without knowing whether the two share a PCIe
host bridge, because the coordinates stop at the outermost bridge.

Where two levels are indistinguishable the **further** is reported, because the value feeds a
proximity claim and overclaiming closeness is the error nothing downstream can catch. A missing
coordinate yields `UNK`, never a distance.

**Withholding a label is implemented as removing it.** The `NodeFeature` the DM writes is otherwise
add-only, so a key that stops being reported would not stop existing; the label would read `true`
for as long as the object lived while the same pass's inventory reported the link as broken. The
removal is scoped to the `rdma.` prefix and is skipped entirely when the enumeration failed:
deleting on a failed read makes the same unsupported claim as publishing an empty inventory on one.

> **Every label here describes the whole node, so each drops detail on purpose.** The label can say
> that *some* accelerator sits `PIX` from *some* NIC. It cannot say that the accelerators a given
> workload receives do, and a node label has no field for one accelerator's distance. A node-level
> proximity claim is sound only for a request holding its accelerator **exclusively**: for a sliced
> or shared one, the fraction you are given need not be the close one. A consumer needing the finer
> answer reads `Devices`, which carries the per-interface truth.

The `rdma.numa` set is joined with an underscore, not a comma. A comma is not a valid label value
character and it does not fail validation: the sanitizer every label value passes through drops it
silently, so `{0,1}` would publish as `01` and read as node 01.

## RDMA resource keys

The inventory and the link verdict describe an *RDMA* endpoint. Three device-plugin resources make one
allocatable: the combined interface and local verbs inventory decides which endpoints each key
serves. Link verdicts and the active `DevicesRDMASelectionPolicy` determine token health, and each
token carries its endpoint's known *NUMA* affinity.

The keys are node-level and carry no
manufacturer: a network interface belongs to the node rather than to a vendor.

| key | allocation mode | `1` means | tokens per endpoint |
|---|---|---|---|
| `device.gpustack.ai/rdma` | exclusive | one whole interface | 1 |
| `device.gpustack.ai/rdma.shared` | shared | one concurrent use of one interface | 64 |
| `device.gpustack.ai/rdma.partitioned` | partitioned | one *SR-IOV* virtual function | 1 per virtual function |

EFA is allocated under none of these keys. AWS's EFA device plugin advertises its own
`vpc.amazonaws.com/efa` key, and an EFA allocation follows that plugin's capacity rather than
`Devices.spec.interfaces[]`.

The mode is **read off the node, never chosen**:

| Interface | Serves | `Endpoints` |
|---|---|---|
| an *SR-IOV* physical function with virtual functions configured | `partitioned` only | each of its virtual functions |
| anything else — a physical function with none configured, or not a physical function | `exclusive`, `shared` | the interface itself |

A physical function with virtual functions configured does not also serve the whole-function modes:
the node was put into that state before the Device Manager started, and nothing here can change it
at run time. Being a physical function and having virtual functions configured are separate facts
in the record, and both are read; either alone sends a record the other distinguishes into the
wrong branch.

An endpoint with no bound *RDMA* device name is advertised in no mode at all: the name is what an
allocation resolves to a character device, so an endpoint without one has nothing to hand over. A
node whose *RDMA* tree exists but could not be read produces exactly that shape, an `Unverified`
record with no device, and advertises zero.

A software-carried interface has an empty name for a different reason. Its device is advertised
under its own name from the verbs inventory, so the endpoint is advertised once, as `rxe0`, not zero.

`ListAndWatch` marks an endpoint's tokens `Unhealthy` when its link verdict is `Failed` or its HCA
is not selected. When selection resolves successfully, `OK`, `Unverified` and no link record
advertise `Healthy` for selected endpoints. A missing link record does not establish failure: an
endpoint reaches this gate only when it names an *RDMA* device.

An invalid policy, conflicting policies or unknown resolution selects no HCAs. All *RDMA* tokens
then report `Unhealthy`. Unselected endpoints retain their advertised IDs, just like failed endpoints.
Policy updates change subsequent advertisements and allocation calls without draining the node or
disrupting running containers. Read [Selection policy](../docs/modules/rdma/operations/index.md#selection-policy) for status
and failure behavior.

**A `Failed` endpoint keeps its tokens rather than dropping them.** The kubelet checkpoints the
exact device IDs it offered a container, and withdrawing an advertised ID strands that checkpoint.
The holder keeps its allocation while new `Pod`s are granted none, and a container that restarts
while the link is down cannot re-establish its allocation, because the checkpoint check requires
every offered ID still healthy. It stays stuck until the link heals.

Shared tokens are interleaved in outer-round / inner-endpoint order. `GetPreferredAllocation`
uses the same round-robin selection: it takes one available token per eligible endpoint before
assigning a second token on any endpoint. Multi-unit `rdma.shared` requests therefore spread across
distinct eligible HCAs first; repeated shares of one HCA still produce only one injected verbs node.

Every advertised token with known affinity carries a `TopologyInfo` naming its endpoint's own
*NUMA* node. A virtual function falls back to its parent's affinity when its own is blank (the kernel
declining to answer), and when neither answers, **no hint is attached rather than one naming node
0**: under `single-numa-node` the hint decides admission, so a stand-in value would place a
container against a proximity nobody measured.

A hint's unit is the *NUMA* node; a shared PCIe switch is finer than a hint can express (see
[`pciRootId` above](#pcirootid-and-pciswitches)).

The `partitioned` family is the one place an *RDMA* token publishes a hint where its accelerator
counterpart publishes none: an *RDMA* partition token names exactly one virtual function, whose
affinity a hint can honor, while an accelerator partition token names no accelerator at all. What
that means for a request pairing the two is stated with the request rules
([Accelerator Requests](../docs/modules/devices/requests/index.md#numa-alignment-conditions)).

> **Why** one interface serves many shared holders — its multiple queue pairs are how the hardware
> is meant to be used, with the isolation done by firmware and kernel, so several processes on one
> is ordinary use rather than oversubscription. The count is a scheduling setting, not a hardware
> limit, and nothing is injected or intercepted to enforce it.
>
> It matches the default the ecosystem's own shared-*RDMA* device plugin ships, so a workload written
> against that plugin meets no tighter limit here. There is one pooled key rather than two because
> two would draw on the same interfaces without decrementing each other, leaving neither count a
> ceiling.

Allocations create no ledger entry in `Devices.status`, no `Pod` annotation and no in-process
reservation. Each response uses the current interface inventory, local verbs snapshot and active
selection. No cluster-level view maps a `Pod` to its granted interface; inspect the container's
injected device nodes and `GPUSTACK_RDMA_DEVICES` value.

The Device Manager registers one *RDMA* resource server per mode with kubelet, once per node.

Every node the Device Manager serves on Linux runs the servers, accelerator or not, so a node with
no *RDMA*-capable interface registers all three keys with zero devices.

Registering zero devices is a published fact, not an absence of one. `ListAndWatch` re-reads the
inventory, so a device that appears when a driver loads is picked up by the next pass, with no second
mechanism for the same fact. The `--no-shared` and `--no-partitioned` switches drop the matching
families; exclusive is ungated.

## Allocation response

A granted token is resolved against one captured inventory combining *`Devices.spec.interfaces`*,
local verbs observations and the active selection policy. The container receives:

- the endpoint's own verbs character device, resolved from its *RDMA* device name;
- the node-level connection-manager device (`rdma_cm`), once per response however many endpoints
  were granted, and only where the host has one;
- `GPUSTACK_RDMA_DEVICES`, the sorted, unique comma-joined HCA names without `=`, and an exact
  `NCCL_IB_HCA` filter with one leading `=`, in all modes
  ([values and startup use](../docs/modules/rdma/operations/index.md#injected-devices));
- read-only host user-space verbs driver mounts for matched UB-bus *RDMA* DPUs (such as Huawei
  `0xcc08:0x8200` `hrn5` libraries), read via `/host` from `rdma_devices.conf` under
  `/usr/local/Ascend/Ascend-Docker-Runtime` or `/etc/ascend-docker-runtime.d` with per-device
  built-in `hrn5` fallback. Targets must be canonical regular files outside `/dev`, `/proc`, and
  `/sys`; absent files degrade gracefully, non-matching HCAs get none, and `ASCEND_RDMA_DEVICES` is never set.

When no granted endpoint remains eligible under the active selection policy, the response sets
`GPUSTACK_RDMA_DEVICES=""` and `NCCL_IB_HCA=""` and injects no character device nodes. Existing
containers are not rewritten.

If the endpoint's verbs device cannot be resolved from the host's *RDMA* inventory, allocation
fails with a diagnostic naming the locations checked.

Only granted HCA device nodes are injected. Repeated HCA names produce one device mapping in the
response; this leaves advertised IDs, token counts and identity migration unchanged.
A granted token that names no endpoint of its family is refused, and a missing required device
node fails the whole allocation without partial output.

Two limits, stated rather than omitted. The injected set is evidenced for RoCE and for nothing else:
no reading behind this repository says what a classic InfiniBand fabric additionally needs, so a
container on such a host can be granted an endpoint, open it, and still fail inside its own
transport library. And the two layouts above are exercised against fixture trees; which one a live
host answers through has not been read yet.

## Scale-up fabric

The network inventory includes kernel interfaces and Linux verbs *RDMA* devices.
Beside it, several accelerator generations carry a **scale-up fabric** of their own: an interconnect
over which accelerators address one another's memory directly, and which on the newest generations
**spans machines**. That fabric is invisible to the interface inventory: it has no kernel interface,
no PCI function of its own, and no IP.

It is recorded per accelerator, in *`spec.groups[].accelerators[].topology.fabric`*:

The fragment illustrates fields from different manufacturers; no single manufacturer publishes them all:

```yaml
apiVersion: worker.gpustack.ai/v1
kind: Devices
metadata:
  name: node-0
spec:
  groups:
    - accelerators:
        - topology:
            fabric:
              kind: ub  # ub, nvlink or xgmi; IDs do not share a namespace across kinds.
              id: <domain-id>  # Domain identity, comparable across nodes.
              type: pod-1d  # Shape, such as pod-1d, server-8p or card-4p.
              cliqueId: <clique-id>  # Addressable subset when the domain is partitioned.
              memberCount: 8  # Number of members reported by the domain.
              nodeIndex: "0"  # Machine index as numbered by the domain.
              rackId: "0"  # Rack as numbered by the domain.
              endpoints:  # This accelerator's own fabric addresses.
                - <endpoint>
```

**Four of these are published only for a super pod.** `id`, *`memberCount`*, *`nodeIndex`* and *`rackId`*
are withheld on an Ascend node that is in none. The driver answers the super pod query even there,
since that answer is what establishes the shape, so the shape alone does not decide it. The rule is
the vendor's own:

- the two pod shapes are in a super pod;
- a `server-8p`, `card-1p` or `card-4p` is in one exactly when the driver reports an id and a size
  that are not its invalid markers (the "super server", whose id the vendor's own rank table spans
  machines with);
- a `server-16p` or `server-32p` never is.

Membership is established by `id` alone, so each of the other three carries its own check on top of
that: a domain can be identified while its size, this machine's index in it, or its rack are not.
*`kind`*, `type` and `endpoints` travel either way. Publishing an invalid marker would hand one domain
to every unrelated machine carrying it (or sort this one as the pod's four-billionth member), while
reading the shape alone would cost a real super server the domain it is in.

> **Why per accelerator, when a domain plainly spans machines** — because it also **cross-cuts** a
> machine. NVIDIA reports a clique per GPU and one node can hold several; AMD's hive id is likewise
> read per GPU. A node- or group-level field would flatten that. The domain itself is a **derived
> aggregation** (the accelerators sharing *`kind`* and `id`), which is the same rule the interface
> inventory follows: publish comparable coordinates, never a stored cross-reference.

**What each manufacturer publishes differs, and absence is not uniform.**

| Manufacturer | Concept | Reports | Recorded today |
|---|---|---|---|
| Ascend A5 (950) | super pod, over the UB fabric | domain id, shape, member count, server index, rack, per-accelerator endpoints | Yes |
| NVIDIA | NVLink / MNNVL domain | fabric cluster uuid, clique id | Yes — once the fabric manager has registered the accelerator, and not before |
| AMD | XGMI hive | hive id | No — the record is designed for it, the detector does not fill it |
| Cambricon | MLU-Link | **no domain identity at all**, only per-link remote information | No — it describes an *edge list*, which this record cannot hold |

**On NVIDIA the record appears only after registration completes.** The driver reports a registration
state beside the two identifiers, and the fabric manager is what fills those in. A generation with no
fabric, one that has not started registering and one still negotiating have no cluster assigned yet;
an ordinary card answers the query with the not-supported state and zeros. Publishing that would give
every machine in that state one shared domain, and this id is compared across machines.

A registration that completed with an error, and an all-zero cluster uuid, are refused on the same
grounds: neither identifies a cluster.

**RoCE is unreadable on Ascend A5, by construction.** *`topology.roce`* is always absent there, and that
is not a gap to fill: the dcmi V2 API that generation serves declares no device-IP and no
device-gateway entry point, so the question cannot be asked. Its cross-machine addressing lives in
the `endpoints` above instead.

> **Why `endpoints` are published unparsed** — each is a UB endpoint identifier as 32 lowercase hex
> characters, and every derived field a consumer wants (the function entity, the die, the port,
> whether the endpoint carries device-to-device traffic) is a bit field *inside* those bytes. Parsing
> them here would mean tracking a vendor bit layout that only the vendor may change, in an API that
> cannot change with it. A consumer assembling a communication plan derives what it needs; this
> record's job is to make sure it has the bytes to derive it from.

Two node labels sit alongside the *RDMA* labels above:

| Label | Value | For |
|---|---|---|
| `feature.gpustack.ai/fabric.domain` | `<kind>-<id>`, and `<kind>-<id>-<clique>` where the manufacturer partitions a domain — `ub-7`, `nvlink-<32 hex>-1` | a selector pinning "same domain" |
| `feature.gpustack.ai/fabric.members` | the member count | informational |

The kind is inside the value, not just the key, because a bare `7` could name an Ascend super pod
and an AMD hive alike. *`fabric.domain`* is withheld unless every accelerator on the node reports
the same domain: a node whose accelerators sit in different domains has no single answer, and
publishing one of them would advertise co-location the hardware does not offer.

The clique is in the value for that same reason one level down. Two NVIDIA accelerators sharing a
cluster uuid but not the clique inside it are on one fabric and still cannot address each other, so
naming the cluster alone would promise co-location to the nodes on the far side of a partition,
which is exactly where this value is compared. A manufacturer reporting no clique keeps the two-part
form.

*`fabric.members`* also needs a nonzero count that every accelerator agrees on. It can
therefore be absent where *`fabric.domain`* is present: a manufacturer that names a domain without
sizing it, or two cards in one domain reporting different sizes, publishes the domain alone.

Like `rdma.capable`, a key that stops being reported is **removed**, so a node taken out of its super
pod loses the label rather than keeping a domain it has left.

That removal is what forces the reduction over the **whole node** rather than one detect pass. A
mixed-vendor node has one Device Manager `DaemonSet` per manufacturer writing this one object, so a
per-pass answer would claim the GPU is in the NPU's super pod, and the two passes would delete each
other's key forever. A pass that cannot read the node's other manufacturers withholds nothing and
leaves the labels as published.

## Single-node accelerator topology

Single-node topology reports pairwise accelerator interconnects and GPU/NPU-to-RDMA affinities across
all 11 supported manufacturers plus `mock` via the optional `device.AcceleratorTopologyDetector`
interface, refreshed only on outer detect passes off the 15s monitor loop.

### Tiers and normalization

`NormalizeTopology` turns raw per-vendor `DeviceTopologyMatrix` answers into symmetric 0-based
matrices (`distances`, `tiers`, `labels`), `crossCpuPairs` (`NODE` or `SYS`), and `degradedPairs`
(degraded endpoints on `LINK`, or 0-active-lane total link loss forcing PCIe/cross-CPU fallback):

| Distance | Code | Tier | Display labels |
|---|---|---|---|
| `TopologyDistanceSelf` | `0` | `self` | `SELF` |
| `TopologyDistanceLink` | `5` | `fast` | `NV<n>` / `NVLink`, `HCCS`, `UB`, `SIO`, `XGMI`, `MetaXLink`, `MTLink`, `ICNLink`, `MLULink` |
| `TopologyDistancePIX` | `10` | `switch` | `PIX` |
| `TopologyDistancePXB` | `20` | `switch` | `PXB` |
| `TopologyDistancePHB` | `30` | `host` | `PHB` |
| `TopologyDistanceNode` | `40` | `cross_cpu` | `NODE` |
| `TopologyDistanceSys` | `50` | `cross_cpu` | `SYS` |
| `TopologyDistanceUnknown` | `100` | `unknown` | `UNK` |

Unpopulated off-diagonal `0` entries normalize to `UNK` unless the pair shares a physical card
(`bdf` or `parentUuid`). Per-lane query failures isolate individual lanes and omit `linksCount` /
`linksActiveCount` (`nil`) when zero lanes can be queried rather than falsely flagging degradation.

### PCIe and Ascend UB

`device.BusDistance` and `feature.gpustack.ai/rdma.distance` keep `pciRootId` / `pciSwitches`
compatibility (where `PHB` is not separated from `NODE`). Single-node topology and GPU/NPU-to-RDMA
affinity instead walk `/sys/bus/pci/devices/<bdf>` inside a symlink-confined `sysfsRoot` (64 KiB
read cap, no CLI subprocesses) up to the `pciDDDD:BB` root complex and `numa_node`, distinguishing
`PIX`, `PXB`, `PHB`, `NODE`, `SYS`, and `UNK`.

On Ascend V2 (`950`), `DetectAcceleratorTopology` derives pairwise `UB` (`fast`) links between NPUs
sharing a valid `ub` scale-up fabric domain, while `DetectAcceleratorRDMAAffinities` resolves
UB-bus `hrn5_*` ports via DCMI V2 `dcmiv2_get_topo_info_by_device_id_and_nic_name` (`TOPO_TYPE_UB =
8` → `UB`/`fast`, `9`/`10`/error → `UNK`; see [Ascend A5 Matrix](ascend-a5-matrix.md#ub-topology-and-rdma)).

## RDMA port counters

Read-only *RDMA* health collection discovers physical `pci` (normalized `pciBdf`) and `ub`
(`hrn5_*`, `allocationUnit` set) ports across all operational states `0..5` (`UNKNOWN`, `DOWN`,
`INIT`, `ARMED`, `ACTIVE`, `ACTIVE_DEFER`), excluding software adapters (`rxe`, `siw`), parentless
virtual devices, and *SR-IOV* VFs (`physfn`).

### Netdev resolution and counters

Netdev resolution prefers a physical PF under `device/net` (`dev_port == port-1`, single-netdev
single-port fallback, or `phys_port_name`) so VLAN or bond subinterfaces never shadow PF stats, and
falls back to `ports/<P>/gid_attrs/ndevs/*` (skipping empty or `EINVAL` slots) when `device/net`
disappears after `ub-host-device-cni` moves an interface into a `Pod` netns.

All 13 canonical counters (`link_down`, `pcs_symbol_errors`, `fec_corrected_bits`,
`fec_corrected_blocks`, `fec_uncorrectable_blocks`, `port_rcv_errors`, `port_xmit_discards`,
`excessive_buffer_overrun_errors`, `np_cnp_sent`, `rp_cnp_handled`, `out_of_buffer`, `rx_bytes`,
`tx_bytes`) prioritize 64-bit `hw_counters` and Generic Netlink `ethtool` over legacy `counters/`.

InfiniBand 4-byte word counters scale by `4` (vs `1` for Ethernet `statistics/{rx,tx}_bytes`).
Missing, `EOPNOTSUPP`, and `UINT64_MAX` readings stay `nil`, and all three *FEC* counters stay
separate.

### Host-netns ethtool isolation

`device-manager` keeps `hostNetwork: false` on multi-vendor nodes. When `/proc/thread-self/ns/net`
differs from `/proc/1/ns/net` (`os.SameFile`), the pure-Go Generic Netlink `ethtool` client batches
one `runtime.LockOSThread()` `setns(/proc/1/ns/net)` per poll round with 2s `SO_RCVTIMEO` /
`SO_SNDTIMEO`, verifies each netdev's `ifindex` against sysfs (skipping container-moved netdevs),
and lets the OS thread terminate without unlocking if restoring the original netns fails.

## Topology subresource and CLI

To avoid etcd write amplification and `Devices` CRD bloat, `Devices` (`v1alpha1` and `v1`) stays
unchanged. `api/worker/v1` defines a non-CRD `DevicesTopology` object served read-only on cluster
path `/apis/worker.gpustack.ai/v1/devices/<node>/topology`:

- Verifies the target `Devices` object exists (`404` otherwise), deduplicates Ready non-terminating
  `device-manager` `Pod`s per `gpustack.ai/manufacturer` (including `mock`), fetches HTTPS
  `/topology/snapshot` (`:32443`), returns `503` if Ready `Pod`s exist and all fail, and merges
  sorted per-manufacturer topologies, deduplicated `rdmaPorts`, and `(adapter, port)`-keyed
  `rdmaAffinities`.
- Host CLI `gpustack-operator device-manager topology --output yaml|json` runs one pass including
  live `rdmaCounters`. Opt-out flags `--no-accelerator-metrics`, `--no-interface-metrics`, and
  `--no-topology` default to `false` (details in [Observability](../docs/operate/observability/index.md)).

## Inspecting the record

```bash
# the fabric domain of every accelerator on one node
kubectl get devices <node> -o json |
  jq '[.spec.groups[].accelerators[] | {id, fabric: .topology.fabric}]'

# which nodes are in one Ascend super pod, and which are in one NVLink clique
kubectl get nodes -l feature.gpustack.ai/fabric.domain=ub-7
kubectl get nodes -l feature.gpustack.ai/fabric.domain=nvlink-5b0e112233445566778899aabbccddef-1

# the inventory and every link verdict, for one node
kubectl get devices <node> -o jsonpath='{.spec.interfaces}' | jq

# every RDMA endpoint and its link state — nested virtual functions included, and selected by
# "bound OR carrying a verdict", because an unreadable tree records `rdma: false` with a verdict
# and still counts toward the label
kubectl get devices <node> -o json |
  jq '[.spec.interfaces[] | (., (.virtualFunctions // [])[])]
      | map(select(.rdma or .link)) | map({name, pciBusId, rdmaDevice, rdmaSoftware, link})'

# every node whose usable RDMA is all software-carried
kubectl get nodes -l feature.gpustack.ai/rdma.software=true

# the three RDMA resource keys and their healthy-token counts on one node — partitioned counts
# virtual functions; shared counts 64 per whole-function endpoint
kubectl get node <node> -o json |
  jq '.status.allocatable | with_entries(select(.key | contains("gpustack.ai/rdma")))'

# which nodes a selector on the gate would pick
kubectl get nodes -l feature.gpustack.ai/rdma.capable=true

# single-node accelerator topology, RDMA ports, and GPU/NPU-to-RDMA affinities
kubectl get --raw /apis/worker.gpustack.ai/v1/devices/<node>/topology | jq
gpustack-operator device-manager topology --output json
```

A node whose link is broken carries the state in `Devices` and **not** the label, which is the pair
to check when a selector on the gate stops picking a node that still has the hardware.

---

**See also** — [Device Discovery](devices-discovery.md) (the accelerator side of the same ledger) ·
[Scheduling Chain](devices-scheduling.md) (how a node label reaches a flavor selector) ·
[Ascend A5 Matrix](ascend-a5-matrix.md#ub-topology-and-rdma) (Ascend A5 on-die UB vs Host RoCE DPU boundaries) ·
[Accelerator Requests](../docs/modules/devices/requests/index.md) (the request rules the *RDMA* keys obey) ·
[RDMA Operations](../docs/modules/rdma/operations/index.md) (how many endpoints a workload asks for, and the kubelet
policy that aligns them with its accelerators) ·
[RDMA Metrics](rdma-metrics.md) (the `gpustack_rdma_*` port families) ·
[Observability](../docs/operate/observability/index.md) (opt-out flags, Grafana dashboard, and alerting rules) ·
[Preflight Checks](../docs/modules/devices/preflight/index.md) (the same link check, before anything is installed)
