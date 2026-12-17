# Nebius standalone compute VM

Provision a single Nebius AI Cloud VM with a public IP reachable over SSH.

## What it does

- Creates a virtual network (`nebius_vpc_v1_network`) and a subnet
  (`nebius_vpc_v1_subnet`) inheriting the network's default private/public
  address pools.
- Creates a security group (`nebius_vpc_v1_security_group`) with an SSH
  ingress rule (`TCP/22` from `0.0.0.0/0`) and an egress rule (allow all).
- Creates a single VM (`nebius_compute_v1_instance`) with a managed boot disk,
  an auto-allocated public IP, and cloud-init injecting an SSH user + key.

## Prerequisites

1. Install the [Nebius CLI](https://docs.nebius.com/cli) (version 0.12.296 is recommended) and `terraform`.
2. A Nebius Service Account with an authorized key. Export:
   ```bash
   export NEBIUS_SA_ID="serviceaccount-..."
   export NEBIUS_AUTHKEY_PUBLIC_ID="publickey-..."
   export NEBIUS_AUTHKEY_PRIVATE_PATH="$HOME/.nebius/authkey/private.pem"
   ```
3. An SSH public key on disk (default `~/.ssh/id_ed25519.pub`) — injected into
   the VM via cloud-init. Override the path with `-var='ssh_public_key=...'`.
4. A Nebius project ID (`project_id`, e.g. `project-...`) — its region fixes
   VM placement and platform availability (see the reference table below).

## Usage

```bash
cd testing/infra/computes/nebius
terraform init

terraform plan  -var='project_id=project-...'
terraform apply -var='project_id=project-...'

terraform output -raw ssh_command
# ssh -i <ssh_private_key> ubuntu@<public_ip>

terraform destroy   # no -var needed -- project_id is carried across from the last apply
```

The SSH source CIDR (`0.0.0.0/0`) and SSH username (`ubuntu`) are fixed; the
VM only accepts key-based auth via `ssh_public_key`.

## Variables

| Variable | Description | Default |
|---|---|---|
| `project_id` | Nebius project ID (required); its region fixes VM placement & platform availability | *(required)* |
| `name_prefix` | Prefix for the VM and its network/subnet/security-group names (a random suffix is appended) | `gpustack-nebius` |
| `ssh_public_key` | Path to the SSH public key injected into the VM via cloud-init | `~/.ssh/id_ed25519.pub` |
| `instance_type` | `platform` and `preset` are required; `image_family` is optional and resolved from the live catalogue when omitted; `gpu_cluster_id` is optional and joins the VM to an already-existing GPU cluster's InfiniBand fabric | `{ platform = "gpu-h100-sxm", preset = "1gpu-16vcpu-200gb" }` |
| `public_ip` | Allocate a public IPv4 address | `true` |
| `boot_disk_type` | Boot disk type (`NETWORK_SSD`, `NETWORK_HDD`, `NETWORK_SSD_NON_REPLICATED`, `NETWORK_SSD_IO_M3`) | `NETWORK_SSD` |
| `boot_disk_size_gb` | Boot disk size, in GiB | `100` |

## Outputs

| Output | Description |
|---|---|
| `vm_name` | Name of the VM instance |
| `public_ip` | Public IPv4 address of the VM |
| `image_family` | The family the VM was built from: pinned, or resolved from the platform |
| `image_architecture` | The resolved image's CPU architecture (null when the family was pinned) |
| `private_ip` | Private IPv4 address of the VM |
| `ssh_command` | Ready-to-run SSH command to reach the VM |

## Platform, preset and image family

Region is implied by `project_id`'s project -- Nebius resources take no `region`
field, and which platforms exist varies by region.

**You give the platform and the preset; the image family is resolved for you.**
Leave `instance_type.image_family` out and the module asks Nebius which family
that platform recommends, takes the newest, and validates the platform and the
preset in the same call. So a platform Nebius adds tomorrow works with no change
here -- and an ARM64 platform gets its ARM64 family instead of the AMD64 one a
hand-written table would have handed it.

```bash
# the default: gpu-h100-sxm / 1gpu-16vcpu-200gb, family resolved (ubuntu24.04-cuda13.0)
terraform apply -var='project_id=project-...'

# a CPU box; the family resolves to ubuntu24.04-driverless
terraform apply -var='project_id=project-...' \
  -var='instance_type={platform="cpu-d3",preset="4vcpu-16gb"}'
```

The resolved family and its CPU architecture are module outputs (`image_family`,
`image_architecture`).

To see what the API currently offers:

```bash
project=project-...
region=$(nebius iam v2 project get --id "$project" --format json | jq -r .spec.region)

nebius compute platform list --parent-id "$project" --format json \
  | jq -r '.items[] | "\(.metadata.name): \([.spec.presets[].name] | join(", "))"'

nebius compute image list-public --region "$region" --format json \
  | jq -r '.items[] | select((.spec.recommended_platforms // []) | length > 0)
          | "\(.spec.image_family) <- \(.spec.recommended_platforms | join(", "))"'
```

### Pinning the family, and what it opts out of

```bash
terraform apply -var='project_id=project-...' \
  -var='instance_type={platform="cpu-d3",preset="4vcpu-16gb",image_family="ubuntu24.04-driverless"}'
```

Pinning skips image selection and its boot-disk minimum check. When a GPU
cluster or fabric is requested, the preparation step still checks the platform
and preset, even with a pinned image.

### Joining an InfiniBand GPU cluster

```bash
terraform apply -var='project_id=project-...' \
  -var='instance_type={platform="gpu-h100-sxm",preset="8gpu-128vcpu-1600gb",gpu_cluster_id="computegpucluster-..."}'
```

A VM has no RDMA devices unless it joins a GPU cluster's InfiniBand fabric, and
it can join only when it is created -- adding `gpu_cluster_id` afterwards
replaces the VM. Find the ID with
`nebius compute gpu-cluster list --parent-id <project-id> --format json`.

Preparation checks `allow_gpu_clustering` for the preset and verifies that an
explicit cluster belongs to the project. Alternatively set `infiniband_fabric`
to a name or `auto`; the module reuses an existing GPU cluster on that fabric
by default, or creates one if needed. Set `reuse_gpu_cluster = false` to create
one. A GPU cluster is an isolation boundary: two clusters on the same fabric
do not automatically share RDMA connectivity. Run the preparation workflow
below with the same variables before applying the example above.

Two consequences worth knowing before you pin:

- **Pass it on every operation, not just apply.** A `-var` given only on apply is
  not remembered at destroy: `.last-apply.auto.tfvars.json` deliberately
  snapshots only variables that have no default, and `instance_type` has one. A
  destroy without the pin runs the lookup again, and so needs the CLI.
- **An unpinned plan re-reads the live catalogue.** If Nebius publishes a newer
  family for your platform, the next plan proposes **replacing** the VM. Pin the
  family for anything you intend to keep.

### Boot disk

`boot_disk_size_gb` is checked twice at plan time: against the disk type's own
granularity (`NETWORK_SSD_NON_REPLICATED` and `NETWORK_SSD_IO_M3` are allocated
in whole 93 GiB units; `NETWORK_SSD` is 1-8192 GiB), and -- when the family is
resolved rather than pinned -- against the minimum the image itself publishes
(10 GiB driverless, 40 GiB CUDA), rounded up from the bytes the API reports.

## Preemptible instances

Set `instance_type.preemptible = true` to use preemptible capacity and follow
the spot price. Optionally set `spot_max_price` to a decimal string with up to
three fractional digits, or set `spot_pricing_policy_id` to an existing policy
in the same project and platform. These fields are mutually exclusive. A max
price creates a policy owned by this module; a policy ID remains externally
owned. The maximum is per GPU per hour in USD, not a fixed charge or total
budget. Changing the max price replaces the policy and VM. This path has been
checked with mocked Terraform plans, but not with a live Nebius apply.

Set `public_ip = false` to omit the VM's public IPv4 address; the `ssh_command`
output is then null.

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
instance_type = {
  platform                = "gpu-h100-sxm"
  preset                  = "8gpu-128vcpu-1600gb"
  preemptible             = true
  spot_price_from_history = true
  spot_price_ceiling      = "2.000"
  infiniband_fabric       = "auto"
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
