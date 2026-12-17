# Nebius mk8s cluster

Provision a Nebius AI Cloud Managed Kubernetes (mk8s) cluster with CPU and GPU
node groups, and point your local kubeconfig at it.

## What it does

- Creates a virtual network (`nebius_vpc_v1_network`) and a subnet
  (`nebius_vpc_v1_subnet`) inheriting the network's default private/public
  address pools.
- Creates a security group (`nebius_vpc_v1_security_group`) with an SSH
  ingress rule (`TCP/22` from `0.0.0.0/0`) and an egress rule (allow all).
- Creates a `nebius_mk8s_v1_cluster` with a public control-plane endpoint.
- Creates one `nebius_mk8s_v1_node_group` per `cpu_instance_types` key and per
  `gpu_instance_types` key — the key IS the group's name (`cpu`, `gpu-h100`,
  ...), the entry's `node_count` sizes it, and a group that should not exist
  is an absent key rather than a zero count (every node gets cloud-init
  injecting an SSH user + key, same idiom as `computes/nebius`).
- Gives each **GPU** group's nodes a public IPv4 so they can be reached over SSH
  (`public_ip`, default `true`); the CPU group takes none unless its
  `cpu_instance_types` entry's `public_ip` asks for one. See
  [Public addresses](#public-addresses).
- On every **GPU** node, installs `gpustack-node-prep.service` — a boot-time
  oneshot that moves the image's vendor device-plugin **static Pod** manifest
  out of `/etc/kubernetes/manifests/` and, on MIG-capable groups only, disables
  the DCGM services. Both would otherwise fight GPUStack: the static Pod
  advertises the same accelerator resource the GPUStack device plugin does (and
  the kubelet owns it, so `kubectl delete` cannot remove it), and DCGM holds
  driver handles that make a MIG mode switch fail. It runs on **every** boot,
  not just the first, because the provider reboots a node whose GPU health check
  fails — and putting a card into MIG mode is by itself enough to fail that
  check. DCGM is **masked**, not merely disabled: it was observed running again
  hours after a clean disable, pulled back in by the vendor's own units.
- Turns off auto-repair for the `NebiusGPUError` node condition on **every GPU
  node group** — MIG-capable groups and non-MIG presets raise that condition
  through different failures, and the default auto-repair rule shuts the node
  down either way. See [MIG readiness](#mig-readiness).
- Buys a GPU node group from **preemptible** capacity when its
  `gpu_instance_types` entry sets `preemptible = true`. See
  [Preemptible nodes](#preemptible-nodes).
- Attaches a GPU node group to an **InfiniBand fabric** when its `gpu_instance_types`
  entry asks for one — by `infiniband_fabric` (creating a
  `nebius_compute_v1_gpu_cluster` for the group, or reusing an existing project
  cluster already on that fabric when `reuse_gpu_cluster` is true, the default) or
  by `gpu_cluster_id` (attaching to a named, already-existing cluster). This is
  what puts RDMA devices on the node. See
  [InfiniBand fabrics](#infiniband-fabrics).
- After apply, runs `nebius mk8s cluster get-credentials` to merge the cluster
  into `~/.kube/config` as a new context, which becomes the current one (unless
  `switch_kube_context=false`); on destroy it removes that
  context/cluster/user.

## MIG readiness

Putting a card into a hardware partitioning mode is enough, on its own, to fail
the provider's GPU health check: its NVLink topology probe cannot read a
partitioned card. The failure raises the `NebiusGPUError` node condition, and
the **default auto-repair rule for that condition cordons the node and then
shuts it down** — so a MIG test destroys the node it is running on. The first
symptom is rarely the GPU: unrelated Pods start failing to create, because the
node hosting a webhook went away.

The same condition fires on groups that cannot be partitioned at all. On the
non-MIG L40S preset (`gpu-l40s-d` / `2gpu-64vcpu-384gb`),
`node-problem-detector-gpu` fails by itself: it runs
`health-checker run -e mk8s -p 2xL40`, which rejects the platform
(`Invalid platform "2xL40"`) and exits 1, and the detector sets
`NebiusGPUError = True` (`reason: GPUHealthCheckFailedMK8S`) on every node of
the group about 30 seconds after boot. With the default auto-repair live, MK8s
then cordons and stops those healthy nodes in an endless loop and the node group
never leaves `PROVISIONING`.

So the Terraform turns that auto-repair rule off on **every GPU node group**,
not only the MIG-capable ones: `auto_repair.conditions` names `NebiusGPUError`
with `{ status = "TRUE", disabled = true }`. The condition is still reported and
still visible in `kubectl describe node`; it is simply no longer node-fatal.
Every other auto-repair rule keeps its default. The `status = "TRUE"` is
load-bearing: without it the Nebius API stores `CONDITION_STATUS_UNSPECIFIED`,
which matches nothing, and the disable does not take.

The other MIG-readiness measure stays gated on MIG:
`gpustack-node-prep.service` masks `nvidia-dcgm` / `nvidia-dcgm-exporter` on
MIG-capable groups only, because they otherwise hold driver handles that make
`nvidia-smi -mig 1` fail.

Neither is reversed automatically. If you want the platform's GPU auto-repair
back on a cluster you are done partitioning, drop the `auto_repair` block and
re-apply.

`nvidia-fabricmanager` is deliberately left running — MIG does not require it to
be stopped, and stopping it breaks NVLink for whole-card workloads on the same
node.

### Groups that cannot be partitioned

MIG is a datacenter-SXM feature. An `gpu-l40s-*` or `gpu-rtx6000` card has no
MIG at all, and masking DCGM on such a group is pure damage: it would lose its
GPU telemetry for a capability it will never have.

That is what the per-group `mig` flag gates. It defaults to whether the group's
platform appears in `main.tf`'s `mig_platforms` list (`gpu-h100-sxm`,
`gpu-h200-sxm`, `gpu-b200-sxm`, `gpu-b200-sxm-a`, `gpu-b300-sxm`); anything else
is treated as non-partitionable and keeps its DCGM telemetry. The
`NebiusGPUError` auto-repair disable is deliberately not gated on it — it
applies to every GPU node group, because on non-MIG presets the detector raises
the condition on its own (see [MIG readiness](#mig-readiness)): on those cards a
`NebiusGPUError` no longer means only that the GPU is genuinely broken. A
non-MIG group still gets the vendor device-plugin static Pod moved aside —
GPUStack has to own the card either way.

Set `mig` explicitly on a group to override the derivation. Do that as soon as
Nebius adds a partitionable platform this list does not know about: the default
would be `false`, DCGM would stay unmasked, and the first MIG switch would fail
on the driver handles DCGM holds.

## InfiniBand fabrics

A GPU node has no RDMA devices unless its group joined an InfiniBand fabric. Set
`infiniband_fabric` on the `gpu_instance_types` entry and the module creates a
`nebius_compute_v1_gpu_cluster` for that group and attaches its nodes to it.
Without it the accelerators are still there; the interconnect is not.

Two properties of the API shape how this can be used.

**A node joins a fabric only when it is created.** There is no attaching one
afterwards, so a group that will need RDMA must be created with the fabric
already named. Adding it later replaces the group.

**Attachment is allowed by the preset, not by the platform.** On one and the
same accelerator, the whole-node preset permits it and the single-card preset
does not — the single-card preset carves up a host whose interconnect stays with
the host. REQUIRED: read the flag from the API rather than inferring it from the
preset's name.

```bash
nebius compute platform list --parent-id <project-id> --format json \
  | jq -r '.items[] | .metadata.name as $p
           | .spec.presets[] | "\($p) \(.name) \(.allow_gpu_clustering)"'
```

Fabric names are region-scoped. Resource Advice lists configuration and fabric
rows for a tenant; filter by the project's region, platform and preset:

```bash
nebius capacity resource-advice list --parent-id <tenant-id> --all --format json
```

A name the region does not have is refused outright:

```text
code = NotFound desc = no infiniband fabric found with name = "<fabric>"
```

That refusal is the useful case: a typo fails the apply instead of quietly
producing a group without RDMA. Clusters are quota'd per region by
`compute.gpucluster.count`, which counts clusters rather than nodes; read it the
same way as the address quota in [Public addresses](#public-addresses).

### Creating a new fabric cluster

The default shape: name the fabric and the module creates one
`nebius_compute_v1_gpu_cluster` for the group, spending one
`compute.gpucluster.count` unit:

```bash
terraform apply \
  -var="project_id=$NEBIUS_PROJECT_ID" \
  -var='gpu_instance_types={
          gpu-sxm = { platform = "gpu-h100-sxm", preset = "8gpu-128vcpu-1600gb",
                      infiniband_fabric = "fabric-2", boot_disk_size_gb = 400, node_count = 1 }
        }'
```

Set `reuse_gpu_cluster = false` on the group to keep that behavior when a
matching cluster already exists — the historical mode, and the one to pick when
the cluster must be the module's own (created and destroyed with it).

### Reusing an existing GPU cluster

A project already at its `compute.gpucluster.count` limit can still put a new
group on a fabric it has a cluster for. Two ways, both of which attach without
creating anything:

**By fabric, automatically** (the default). With `infiniband_fabric` named and
`reuse_gpu_cluster` left at `true`, the module lists the project's existing GPU
clusters (`nebius compute gpu-cluster list`) and attaches to one whose fabric
matches; it creates a cluster only when no match exists. When several clusters
share the fabric, the lowest cluster ID wins, so the pick is stable across runs.
Preparation records this choice in a local snapshot. Price refreshes retain the
binding; set a new `fabric_selection_revision` to select again. The examples
below require the preparation workflow before `terraform apply`.

**By ID, explicitly.** Name the cluster instead of the fabric — the two are
mutually exclusive on one group, because the cluster already carries its fabric:

```bash
terraform apply \
  -var="project_id=$NEBIUS_PROJECT_ID" \
  -var='gpu_instance_types={
          gpu-sxm = { platform = "gpu-h100-sxm", preset = "8gpu-128vcpu-1600gb",
                      gpu_cluster_id = "computegpucluster-...", boot_disk_size_gb = 400, node_count = 1 }
        }'
```

`reuse_gpu_cluster` is ignored on this path. Find the ID with
`nebius compute gpu-cluster list --parent-id <project-id> --format json`.

**Both reuse modes fail fast on a preset that cannot join.** Attachment is
allowed by the preset (`allow_gpu_clustering = true`), not by the platform, so a
group that asks for a fabric *or* a `gpu_cluster_id` on a preset without it
fails at **plan** — the os/driver data source reads the platform list too and
names the presets of that platform which do allow clustering — instead of at
apply with a provider error that names none of them. A group that asks for no
GPU cluster skips that check entirely: a preset that cannot join a fabric is
perfectly fine on its own.

As with the fabric itself, a node joins an existing GPU cluster only when it is
created — there is no attaching one afterwards — so adding either field to a
live group replaces the group.

## Preemptible nodes

A `gpu_instance_types` entry with `preemptible = true` is provisioned from
preemptible capacity: cheaper, and reclaimable by the platform at any time — the
node can disappear mid-test and its Pods go with it. Use it for a group whose
loss the test can absorb (a second accelerator flavour, a scale-out node), not
for the one hosting the thing under test. The CPU group is always on-demand.

Without a policy, on the node template, `preemptible = true` sets both `preemptible = {}` and
`follows_spot_price = {}`. The spot pricing model is required by the Nebius API
whenever a template is preemptible — a template naming only `preemptible` is
rejected at apply time with `spec.pricing_model is invalid` — so the two always
travel together. The `nebius` CLI equivalents (`>= 0.12.289`) are
`--template-preemptible --template-follows-spot-price`.

A preemptible GPU group can set `spot_max_price` to a decimal string with up to
three fractional digits, or set `spot_pricing_policy_id` to an existing policy
in the same project and platform. The fields are mutually exclusive. A max
price creates a policy owned by this module; a policy ID remains externally
owned. The maximum is per GPU per hour in USD, not a fixed charge or total
budget. Changing the max price replaces the policy and node group. This path
has been checked with mocked Terraform plans, but not with a live Nebius apply.
`boot_disk_type` can also be overridden per GPU group.

`preemptible` is per group, so a cluster can mix both: below, an on-demand H100
group and a preemptible L40S one.

## Public addresses

A public IPv4 is a **quota'd** resource: it is charged against
`vpc.ipv4-address.public.count`, and it counts **allocations, not running
instances** — a *stopped* VM still holds its address and still consumes the
quota. Exhaust it and node-group creation fails at apply time with

```
code = ResourceExhausted desc = Quota limit exceeded ... quota vpc.ipv4-address.public.count
```

leaving the group `tainted` in state, which a re-run does not clear on its own.
Raise the quota (Administration → Limits → Quotas), release an address, or ask
for fewer.

Read the allowance before an apply that asks for addresses:

```bash
# .metadata.parent_id is the tenant the quota lives on
nebius iam v2 project get --id "$NEBIUS_PROJECT_ID" --format json
nebius quotas quota-allowance list --parent-id <tenant-id> --format json \
  | jq -r '.items[]
           | select(.metadata.name == "vpc.ipv4-address.public.count")
           | "\(.spec.region) \(.spec.limit)"'
```

Three properties of that query decide whether it answers the question at all:

- **Ask the tenant, not the project.** A project-scoped list carries
  `status.usage` and **no `limit` field on any record**, so it reports how many
  addresses are in use while saying nothing about how many are allowed. The
  `spec.limit` is on the tenant's record.
- **The quota is per region** — one record per region under the same name. Read
  the one whose `spec.region` is the project's region, not the first match.
- **The name is on `.metadata.name`, not `.spec.name`.** A filter written against
  `spec.name` matches no record and returns an empty list, which reads exactly
  like a tenant that has no such quota at all.

There is no single stock number to plan against. Running the filter above on one
tenant returned **3 in six of its nine regions and 12 in the other three** — a
factor of four between two regions of the same account — and the record does not
say which of those figures is untouched and which was already raised, so neither
can be quoted as the stock one. Plan against the number the query returns for
your project's region, and treat any number you merely remember, including the
two in this paragraph, as an illustration of the spread rather than a value.

The **flag** is per group; the **address, and so the quota unit, is per node**. A group of N nodes with
`public_ip = true` takes N addresses, so a CPU group that raises its `node_count` and asks for an address
takes one per node. Plan the quota per node, not per group, because that is what the provider charges.
Only the groups that need an address take one:

- **GPU groups: `public_ip = true` (default).** A GPU node is driven from outside
  the cluster over SSH — the hardware-partition tests toggle MIG on the card that
  way, and they take the node's address as a run-time input rather than guess it,
  so a GPU node that cannot be reached cannot be partition-tested.
- **The CPU group: none by default.** The accelerator tests drive GPU nodes, not
  this one. Set `public_ip = true` in `cpu_instance_types` for the one workflow
  that does need inbound reach — building images on the node itself, natively,
  instead of under emulation on a workstation of another architecture.

Set `public_ip = false` on a GPU group nobody has to log in to (a scale-out node,
a second flavour that only has to schedule) to bring the requirement down
further. Do it **before** the group exists: the provider's `public_ip_address` is
optional-and-computed, so turning the flag **off** on an already-created group
plans no change at all and the node keeps its address — the group has to be
replaced (`terraform taint`, or remove and re-add it) for the release to happen.

**Only that direction has been exercised.** Turning the flag **on** for a group
created without an address is the opposite case — a value supplied, not a value
withdrawn — and optional-and-computed says nothing about it, so do not read the
sentence above as covering it. Run a plan and look at what it proposes before
assuming that direction is either a no-op or a replacement.

**Dropping the address does not cost the node its internet.** The network's
default route table carries a `0.0.0.0/0` route whose next hop is Nebius' default
egress gateway; for a resource with no public address that gateway NATs the
traffic behind a dynamic address from a pool shared across the region. A
private-only node still joins the cluster, pulls images and installs packages.
What it loses is *inbound* reachability — SSH — which is why the flag tracks who
needs to log in and nothing else.

`clusters/eks` has the same per-group `public_ip` field, with two differences. It defaults to
`true` on CPU groups as well, and turning it off there moves the group into a private subnet and
replaces it, because an EKS node without a public address has no route out of a public subnet.

That last paragraph is **documentation-level**, not a guarantee this module
makes: the default route and its egress gateway arrive with the network Nebius
hands out, and nothing here creates them, asserts them, or checks that they are
still there. No `validate`, `plan` or `apply` in this directory fails if they are
absent — a private-only node would simply have no egress, and the first symptom
would be an image pull timing out.

## Prerequisites

1. Install the [Nebius CLI](https://docs.nebius.com/cli) (version 0.12.296 is recommended), `terraform`, and
   `kubectl`.
2. A Nebius Service Account with an authorized key. Export:
   ```bash
   export NEBIUS_SA_ID="serviceaccount-..."
   export NEBIUS_AUTHKEY_PUBLIC_ID="publickey-..."
   export NEBIUS_AUTHKEY_PRIVATE_PATH="$HOME/.nebius/authkey/private.pem"
   ```
   The same variables authenticate the `nebius` CLI itself (`nebius profile
   create` or equivalent), since the kubeconfig it writes uses an exec
   credential plugin that shells out to `nebius` at `kubectl` time.
3. An SSH public key on disk (default `~/.ssh/id_rsa.pub`) — injected into
   every node via cloud-init. Override the path with
   `-var='ssh_public_key=...'`.
4. A Nebius project ID (`project_id`, e.g. `project-...`) — its region fixes
   node placement and platform availability (see `variables.tf` for the
   region -> platform table).

## Usage

```bash
cd testing/infra/clusters/nebius
terraform init

terraform plan  -var='project_id=project-...'
terraform apply -var='project_id=project-...'

kubectl --context "$(terraform output -raw context_name)" get nodes
kubectl --context "$(terraform output -raw context_name)" get nodes -o wide
# ssh ubuntu@<ExternalIP> for any node in a group with public_ip = true

terraform destroy   # no -var needed -- project_id is carried across from the last apply
```

A successful apply writes `.last-apply.auto.tfvars.json` holding **only**
`project_id`, the one variable with no default, so a destroy (including a retry
after an interrupted one) does not need it on the command line. Terraform
auto-loads any `*.auto.tfvars.json`, on `apply` as readily as on `destroy`, so
nothing that has a default is recorded there: a variable in that file silently
overrides its own default on every later command in this directory, with nothing
on the command line to hint at it. If you ever add to that snapshot, expect a
plain `terraform apply` to keep rebuilding whatever shape it captured.

The default `cpu_instance_types` (one `cpu` entry: `cpu-e2`/`4vcpu-16gb`) and
`gpu_instance_types` (one `gpu-h100` entry: `gpu-h100-sxm`/`1gpu-16vcpu-200gb`)
provision one `cpu` node and one `gpu-h100` node. A GPU group needs only
`platform` + `preset`; its `os` and `drivers_preset` are resolved automatically
from the compatibility matrix for `release` (see below). Override
`-var='cpu_instance_types={...}'` or `-var='gpu_instance_types={...}'` to
change, add, or remove groups: in both variables the map key IS the group's
name and `node_count` inside the entry sizes the group. More nodes of one shape
come from that group's `node_count`; a second map entry buys different
hardware, not a second node of the same shape. A group that should not exist is
an absent key.

A three-node cluster with one on-demand, MIG-capable H100 node, one preemptible
L40S node (Intel host CPU, no MIG) and one CPU node:

```bash
terraform apply \
  -var="project_id=$NEBIUS_PROJECT_ID" \
  -var='gpu_instance_types={
          gpu-h100 = { platform = "gpu-h100-sxm", preset = "1gpu-16vcpu-200gb", node_count = 1 },
          gpu-l40s = { platform = "gpu-l40s-a",   preset = "1gpu-8vcpu-32gb", preemptible = true, node_count = 1 }
        }'
```

Only `project_id` survives in `.last-apply.auto.tfvars.json`, so **re-apply with
the same `-var='gpu_instance_types=...'`** — a bare `terraform apply` falls back
to the single-`gpu-h100` default and destroys the `gpu-l40s` group. `terraform
destroy` needs no vars.

Node groups don't expose per-node IPs in Terraform state, so reach individual
nodes via `kubectl ... get nodes -o wide` -> `ssh ubuntu@<ExternalIP>`; the SSH
source CIDR (`0.0.0.0/0`) and SSH username (`ubuntu`) are fixed, matching
`computes/nebius`. Only a group with `public_ip = true` has an `ExternalIP` at all
— the CPU node has none unless `cpu_instance_types.public_ip` asks for one
([public addresses](#public-addresses)).

### Recovering an interrupted apply

An apply timeout does not prove that creation failed. A node group can exist in
Nebius before Terraform records its ID. A `NotEnoughResources` event reports a
VM scheduling failure; it does not establish that the node group is absent.

Before retrying or destroying, stop the original apply process and its children.
Use the recorded process identity. Keep the original plan, variable file, state,
and provider responses. If apply did not finish, the project snapshot described
above may be missing; pass the original variable file explicitly.

Read the state and the cluster's current node groups. Replace the placeholders
with IDs from this apply's retained records:

```bash
terraform state list
terraform output -raw cluster_id
nebius mk8s cluster get --id <cluster-id> --format json
nebius mk8s node-group list --parent-id <cluster-id> --format json --all
nebius mk8s node-group get --id <node-group-id> --format json
```

If a planned node group exists but its Terraform address is absent, establish
ownership before import. The cluster ID must belong to this apply, and its
parent must be the intended project. The node group's parent must be that
cluster. Match its name, platform, preset, preemptible setting, node count, and
boot disk settings against the retained plan. Exclude IDs that existed before
this apply. A matching name or shape alone does not prove ownership. If the
identity remains uncertain, report the ID and stop before import or deletion.

Import the proven existing group into its planned address. Import records the
existing object; it does not create a replacement. Use the original map key for
`<group-key>`:

```bash
terraform import -var-file=<original-vars.json> \
  'nebius_mk8s_v1_node_group.this["<group-key>"]' <node-group-id>
terraform state show 'nebius_mk8s_v1_node_group.this["<group-key>"]'
```

Before destroy, retain the IDs of owned roots and their managed descendants.
Managed instances identify their parents through the `mk8s-node-group-id` and
`mk8s-cluster-id` metadata labels. A disk's `status.managed_by` identifies its
owning instance. Keep previously proven descendant IDs even if a preempted
instance has disappeared. An omitted `ready_node_count` is unknown readiness;
it does not prevent cleanup of a group whose ownership is proven.

Only after saving that ownership checklist, review the destroy plan and remove
the resources:

```bash
terraform plan -destroy -var-file=<original-vars.json>
terraform destroy -var-file=<original-vars.json>
terraform state list
```

If a node group stays in `DELETING`, inspect its `status.events`. A `Draining`
event can name PodDisruptionBudgets that block eviction of the sole CPU node.
For an isolated test cluster being removed in full, save and remove only those
blocking budgets. Keep budgets in any cluster that will remain in use. The
destroy provisioner may already have removed the local context. Fetch
credentials into a separate kubeconfig before accessing the deleting cluster:

```bash
KUBECONFIG=<cleanup-kubeconfig> nebius mk8s cluster get-credentials \
  --id <cluster-id> --external --force --context-name <cleanup-context>
kubectl --kubeconfig=<cleanup-kubeconfig> --context=<cleanup-context> \
  get pdb -n kube-system -o yaml
```

After destroy, confirm that no managed address remains in state. Query every
recorded cloud ID and require a `NotFound` for that exact ID. Check instances,
disks, and provider-created network resources as well as the Terraform roots.
Compare the remaining inventory with the original inventory to confirm that
pre-existing resources survived. A successful destroy command alone does not
establish complete cleanup. Report any surviving ID and its deletion error.

## Variables

| Variable | Description | Default |
|---|---|---|
| `project_id` | Nebius project ID (required); its region fixes node placement & platform availability | *(required)* |
| `name_prefix` | Prefix for the cluster and its network/subnet/security-group names (a random suffix is appended) | `gpustack-nebius` |
| `release` | Kubernetes version (`<major>.<minor>`) | `1.35` |
| `ssh_public_key` | Path to the SSH public key injected into every node via cloud-init | `~/.ssh/id_rsa.pub` |
| `node_boot_disk_size_gb` | Node boot disk size, in GiB, for every node group (per-group override: `boot_disk_size_gb` in `gpu_instance_types`) | `100` |
| `node_boot_disk_type` | Node boot disk type (`NETWORK_SSD`, `NETWORK_HDD`, `NETWORK_SSD_NON_REPLICATED`, `NETWORK_SSD_IO_M3`) | `NETWORK_SSD` |
| `cpu_instance_types` | CPU node groups as a `map(object)` keyed by node group name (the key IS the name; no prefix is added): `{platform, preset, os, public_ip (optional), node_count}`. `public_ip` defaults to `false`; `true` gives each node an SSH-reachable public IPv4 at one public-address quota unit ([public addresses](#public-addresses)). `node_count` sizes the group — and unlike `clusters/eks`, an edit DOES resize a group that already exists. A group that should not exist is an absent key, not a zero count (the spelling a region holding `compute.instance.non-gpu.vcpu` at zero needs) | `{ cpu = { platform = "cpu-e2", preset = "4vcpu-16gb", os = "ubuntu24.04", node_count = 1 } }` |
| `gpu_instance_types` | GPU node groups as a `map(object)` keyed by node group name (the key IS the name; no prefix is added): `{platform, preset, os (optional), drivers_preset (optional), preemptible (optional), mig (optional), public_ip (optional), boot_disk_size_gb (optional), infiniband_fabric (optional), gpu_cluster_id (optional), reuse_gpu_cluster (optional), node_count}`. `os`/`drivers_preset` default to the newest match from the compatibility matrix for `release`; `preemptible` defaults to `false` ([preemptible nodes](#preemptible-nodes)); `mig` defaults to whether the platform supports MIG ([groups that cannot be partitioned](#groups-that-cannot-be-partitioned)); `public_ip` defaults to `true`, so the node is SSH-reachable, at one public-address quota unit per node ([public addresses](#public-addresses)); `boot_disk_size_gb` overrides `node_boot_disk_size_gb` for the group — set it (e.g. `400`) on groups that pull inference-engine images, which overflow the 100 GiB default into kubelet disk pressure; `infiniband_fabric` attaches the group to that fabric, which is what gives its nodes RDMA devices, and requires a preset whose `allow_gpu_clustering` is true ([InfiniBand fabrics](#infiniband-fabrics)); `gpu_cluster_id` attaches the group to an already-existing GPU cluster instead, mutually exclusive with `infiniband_fabric`; with a fabric named and no `gpu_cluster_id`, `reuse_gpu_cluster` (default `true`) reuses an existing project cluster on that fabric before creating one ([InfiniBand fabrics](#infiniband-fabrics)); `node_count` sizes the group — a key buys a group with its own platform and preset, a count buys more nodes of a shape a group already names, and accelerator quota is granted per platform and preset, so a count above one can be refused where a second key would not be. Unlike `clusters/eks`, an edit DOES resize a group that already exists; a group that should not exist is an absent key | `{ gpu-h100 = { platform = "gpu-h100-sxm", preset = "1gpu-16vcpu-200gb", node_count = 1 } }` |
| `switch_kube_context` | Let `get-credentials` leave this cluster current; `false` restores the previous context | `true` |

## Outputs

| Output | Description |
|---|---|
| `context_name` | The kubectl context merged into `~/.kube/config` |
| `cluster_id` | Nebius mk8s cluster ID |
| `public_endpoint` | Public Kubernetes API endpoint |
| `node_group_names` | Names of the provisioned node groups |
| `ssh_note` | Reminder of how to find and SSH into individual nodes |

## Node-group OS / driver reference

`nebius_mk8s_v1_node_group` has no `image_family` field (unlike a standalone
`computes/nebius` VM) -- the node image is picked from `os` and, for GPU
platforms, `gpu.drivers_preset`. **The supported `drivers_preset` values are
tied to the Kubernetes version, and older CUDA presets are dropped as new
versions land**, so this module resolves both automatically instead of asking
you to track a static table.

### Automatic resolution (`get-compatibility-matrix`)

For each GPU group, a `data.external` runs

```bash
nebius mk8s node-group get-compatibility-matrix \
  --cluster-kubernetes-version <release> --platform <platform>
```

and selects the entry with the **newest** `drivers_preset` (its `os` comes with
it), so you set only `platform` + `preset` per group and `release` on the
cluster. Each `items[]` entry lists an `os`, an optional `drivers_preset`, and
the `compatible_platforms` it applies to. To pin a specific (e.g. older) preset,
set `os` and/or `drivers_preset` on the group to override the auto-pick; run the
command yourself to see the valid combinations.

> **CLI dependency:** because this is a `data.external`, Terraform runs it on
> every `plan`, `apply` **and `destroy`** — the `nebius` CLI (authenticated) and
> `jq` must be on `PATH` whenever you run Terraform against this module, or the
> run (including a teardown) fails.

### Example combinations

| Kubernetes version | `drivers_preset` | `os` | NVIDIA driver |
|---|---|---|---|
| 1.30 | `cuda12` | `ubuntu22.04` | CUDA 12.4 |
| 1.31 | `cuda12` / `cuda12.4` | `ubuntu22.04` | CUDA 12.4 |
| 1.31 | `cuda12.8` | `ubuntu24.04` | 570.x |
| 1.33, 1.34 | `cuda13.0` | `ubuntu24.04` | 580.x |

Applies to `gpu-l40s-a`, `gpu-l40s-d`, `gpu-h100-sxm`, `gpu-h200-sxm`. Note the
break at 1.33: the `cuda12*` presets are **not** implemented for 1.33+ -- only
`cuda13.0` -- so `release = "1.34"` with `cuda12.8` is rejected. (`gpu-b200-sxm*`
use `cuda12.8`/`cuda13.0` on `ubuntu24.04`; check the matrix.)

The older rows are kept for the driver pairing only: **a version near its end of
life is refused outright**, with `spec.control_plane.version - Forbidden: k8s
version <x> is deprecated and cannot be used (end of life: <date>)`, and the
window is generous -- 1.31 was already rejected a month before its 2026-09-01
EOL. The compatibility matrix does **not** catch this (it answers for a
deprecated version just as happily), so the rejection only ever surfaces at
apply time, after the network and security group are created. Raise `release`
and re-apply; the created resources are reused.

### Empty preset / installing drivers manually

Every matrix also exposes an entry with **no** `drivers_preset` (e.g.
`ubuntu24.04` alone): the node boots without GPU drivers and you install the
[NVIDIA GPU Operator](https://docs.nebius.com/kubernetes/gpu/set-up#gpu-drivers-and-other-components)
yourself (this is the path Nebius recommends when you need to customize the
device plug-in, e.g. to enable MIG). **This module does not support that path**:
it always emits `gpu_settings = { drivers_preset = <value> }` for a GPU group,
and the API rejects an empty string with `value is required`. To use the
manual path, extend `main.tf` to omit `gpu_settings` and install the operator
out-of-band; otherwise pass a real preset from the matrix above.

See `variables.tf` for the platform -> region and platform -> preset catalogs
(shared with `computes/nebius`).

## Preparing dynamic settings

For history pricing or any GPU cluster/fabric selection, put the complete
configuration in a variable file and run these commands in this module:

```bash
terraform apply -var-file=nebius.tfvars -target=null_resource.prepare
terraform plan -var-file=nebius.tfvars
terraform apply -var-file=nebius.tfvars
```

For example, `nebius.tfvars` can contain:

```hcl
project_id = "project-..."
cpu_instance_types = {}
gpu_instance_types = {
  gpu = {
    platform                = "gpu-h100-sxm"
    preset                  = "8gpu-128vcpu-1600gb"
    node_count              = 1
    preemptible             = true
    spot_price_from_history = true
    spot_price_ceiling      = "2.000"
    infiniband_fabric       = "auto"
  }
}
```

The first command reads project and pricing or capacity information and writes
`.nebius-resolved.auto.tfvars.json` locally. It creates no Nebius resources.
The full plan checks that the snapshot matches the inputs. To refresh prices,
run the first command again with `-replace='null_resource.prepare[0]'`. A refresh
keeps the fabric and GPU cluster binding; change `fabric_selection_revision`
to request a new selection. Review the full plan before applying: a changed
price replaces its VM or node group and owned pricing policy. Managed boot disks
are deleted when their VM is destroyed.

Set `spot_price_from_history = true` on a preemptible entry to use the larger
of the current price and the highest hourly last-price sample over seven
days, multiplied by 1.50 and rounded up to 0.001 USD per GPU-hour. The sampled
high is not necessarily the highest instantaneous price. Optionally set
`spot_price_ceiling` to a decimal string; the bid is capped at that value, so
it may be below the current market and prevent scheduling. A failed or incomplete
query leaves the previous snapshot untouched. Older CLI versions without the
spot-price commands use the public REST API through `curl`; automatic fabric
selection requires the Resource Advice CLI command. Explicit fabric or cluster
selection remains available when Resource Advice is unavailable, with its
availability recorded as unknown.

`infiniband_fabric = "auto"` selects among matching project-region, platform and
preset rows with fresh, positive availability for the requested capacity type.
It prefers the highest available count, breaking ties by fabric name. Capacity
advice is not a reservation. Set `gpu_cluster_id` to join a specific existing
cluster; it is mutually exclusive with `infiniband_fabric`.

Preparation requires `python3`, `curl`, and the authenticated Nebius CLI;
existing image and compatibility lookups also require `bash` and `jq`. The
examples and mocked checks use CLI 0.12.296; this is a recommendation, not a
minimum for every operation.
