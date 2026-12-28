# External NVIDIA GPU Operator Walkthrough

Run GPUStack Operator alongside NVIDIA GPU Operator so NVIDIA's `nvidia-device-plugin` allocates
`nvidia.com/gpu` while GPUStack still discovers hardware, publishes Kueue scheduling pools, and
runs unified single-container SSH GPU `Instance`s.

Keep `deviceManager.enabled: true` and disable only GPUStack's accelerator allocator
(`deviceManager.allocator.accelerator.enabled: false` or
`global.manufacturers.nvidia.allocator.enabled: false`). Setting `deviceManager.enabled: false`
omits node hardware discovery completely, so GPU `Devices` objects and derived GPU `InstanceType`s
never materialize.

## Contents

- [Summary](#summary)
- [Cluster setup](#cluster-setup)
- [Exclusive and SSH workloads](#exclusive-and-ssh-workloads)
- [External shared pools](#external-shared-pools)
- [Cleanup](#cleanup)
- [Limitations](#limitations)
- [Troubleshooting](#troubleshooting)

## Summary

This walkthrough keeps NVIDIA GPU Operator in charge of device allocation while GPUStack's
`device-manager` continues to detect hardware, maintain each node's `Devices` ledger, export
metrics, and serve *RDMA* device plugins when enabled:

| Layer | Owner | Responsibility |
|---|---|---|
| Driver and container toolkit | Host or NVIDIA GPU Operator | Provides NVIDIA driver libraries and `nvidia` runtime handler |
| Accelerator device plugin | NVIDIA GPU Operator (`nvidia-device-plugin`) | Advertises `nvidia.com/gpu` (or `nvidia.com/gpu.shared`) to kubelet |
| Hardware discovery and *RDMA* | GPUStack `device-manager` (`allocator.accelerator.enabled=false`) | Publishes NFD labels, `Devices` objects, topology, metrics, and *RDMA* |
| Scheduling and workloads | GPUStack `worker` + Kueue | Derives `External` `InstanceType`s, `AcceleratorType`s, `ClusterQueue`s, and `Instance`s |

### Switch comparison

Choose the chart switch that matches what GPUStack should skip on GPU `Node`s:

| Switch | `device-manager` `DaemonSet` | Accelerator plugin | Derived GPU pools |
|---|---|---|---|
| Default (`allocator.accelerator.enabled: true`) | Deployed | GPUStack managed (`EX`, `SH`, `SL`, `PT`) | `Managed` |
| `deviceManager.allocator.accelerator.enabled: false` | Deployed | External vendor plugin cluster-wide | `External` |
| `global.manufacturers.nvidia.allocator.enabled: false` | Deployed | External NVIDIA plugin only; other vendors stay managed | `External` (NVIDIA) |
| `deviceManager.enabled: false` | Omitted | None from GPUStack | CPU-only (no GPU `Devices`) |

### Environment

| Item | Value |
|---|---|
| Cluster | Three `linux/amd64` Kubernetes `v1.35.12` `Node`s with pre-installed NVIDIA drivers and container toolkit |
| Operators | NVIDIA GPU Operator `v26.7.3` (`nvidia/gpu-operator`) and GPUStack Operator |
| Genericized `Node`s | `node-cpu` (CPU control-plane/general), `node-h100-a` (8 × NVIDIA H100 80GB), `node-h100-b` (8 × NVIDIA H100 80GB) |

## Cluster setup

### Step 1: Prepare GPU nodes

Check whether cloud-provisioned GPU `Node`s carry `nvidia.com/gpu.deploy.operands=false`, which
suppresses all NVIDIA GPU Operator operands while `ClusterPolicy` still reports `ready`. Remove
that label on every GPU `Node` that should run `nvidia-device-plugin`:

```bash
kubectl label node node-h100-a node-h100-b nvidia.com/gpu.deploy.operands-
```

If GPUStack Operator previously managed `nvidia.com/gpu` on those `Node`s, cordon and drain live
GPU `Pod`s before switching allocators ([Mode switching runbook](/gpustack-operator/v0.14.0-rc1/docs/getting-started/vendor-prerequisites/index.md#mode-switching-runbook)).

### Step 2: Install NVIDIA GPU Operator

Create a `ConfigMap` in `gpu-operator` carrying the device-plugin profiles used across Steps 2–8:
whole-card `exclusive`, Pattern A (`renameByDefault: true`, advertising `nvidia.com/gpu.shared` at
10 shares per card), and Pattern B (advertising `nvidia.com/gpu` at 10 shares per card). Save
`time-slicing-config.yaml`:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: time-slicing-config
  namespace: gpu-operator
data:
  exclusive: |-
    version: v1
    flags:
      migStrategy: none
  pattern-a-10: |-
    version: v1
    flags:
      migStrategy: none
    sharing:
      timeSlicing:
        renameByDefault: true
        resources:
          - name: nvidia.com/gpu
            replicas: 10
  pattern-b-10: |-
    version: v1
    flags:
      migStrategy: none
    sharing:
      timeSlicing:
        resources:
          - name: nvidia.com/gpu
            replicas: 10
```

Apply the `ConfigMap`, label both GPU `Node`s for `exclusive` first, and install NVIDIA GPU
Operator with its bundled NFD disabled so GPUStack runs the single cluster NFD master
([Single NFD per cluster](/gpustack-operator/v0.14.0-rc1/docs/getting-started/vendor-prerequisites/index.md#single-nfd-per-cluster)):

```bash
kubectl create namespace gpu-operator
kubectl apply -f time-slicing-config.yaml
kubectl label node node-h100-a node-h100-b nvidia.com/device-plugin.config=exclusive --overwrite

helm repo add nvidia https://helm.ngc.nvidia.com/nvidia
helm repo update
helm install gpu-operator nvidia/gpu-operator \
  --namespace gpu-operator \
  --version v26.7.3 \
  --set driver.enabled=false \
  --set toolkit.enabled=false \
  --set nfd.enabled=false \
  --set gfd.enabled=false \
  --set dcgm.enabled=false \
  --set dcgmExporter.enabled=false \
  --set migManager.enabled=false \
  --set devicePlugin.enabled=true \
  --set devicePlugin.config.name=time-slicing-config \
  --set devicePlugin.config.default=exclusive \
  --wait --timeout 8m
```

Keep `driver.enabled=true` and `toolkit.enabled=true` when the host does not pre-install the NVIDIA
driver and container toolkit. Confirm `nvidia-device-plugin` advertises 8 `nvidia.com/gpu` per GPU
`Node`:

```bash
kubectl -n gpu-operator get pods -o wide
kubectl get nodes -o custom-columns=NAME:.metadata.name,GPU:.status.allocatable.'nvidia\.com/gpu'
```

Captured output:

```text
NAME                                   READY   STATUS      RESTARTS   AGE   NODE
gpu-operator-87bb846cc-224wz           1/1     Running     0          2m    node-cpu
nvidia-device-plugin-daemonset-8kxhl   2/2     Running     0          2m    node-h100-a
nvidia-device-plugin-daemonset-mxlbb   2/2     Running     0          2m    node-h100-b
nvidia-operator-validator-h8n6l        1/1     Running     0          2m    node-h100-a
nvidia-operator-validator-lvfng        1/1     Running     0          2m    node-h100-b
```

```text
NAME          GPU
node-cpu      <none>
node-h100-a   8
node-h100-b   8
```

### Step 3: Install GPUStack Operator

Install GPUStack Operator with `deviceManager.enabled=true` (default) and NVIDIA's accelerator
allocator disabled via `global.manufacturers.nvidia.allocator.enabled=false` (or use
`deviceManager.allocator.accelerator.enabled=false` to disable GPUStack's accelerator allocator for
every vendor):

```bash
helm upgrade --install gpustack-operator gpustack/gpustack-operator \
  --namespace gpustack-system --create-namespace \
  --set global.manufacturers.nvidia.allocator.enabled=false \
  --wait --timeout 8m
```

Verify that `gpustack-operator-device-manager-nvidia` runs on both GPU `Node`s alongside
`nvidia-device-plugin` with zero restart loops:

```bash
kubectl -n gpustack-system get pods -l app.kubernetes.io/component=device-manager -o wide
```

Captured output:

```text
NAME                                            READY   STATUS    RESTARTS   AGE   NODE
gpustack-operator-device-manager-nvidia-n8mcp   1/1     Running   0          1m    node-h100-a
gpustack-operator-device-manager-nvidia-vw645   1/1     Running   0          1m    node-h100-b
```

## Exclusive and SSH workloads

### Step 4: Verify derived pools

Confirm that GPUStack derived `External` pools from NVIDIA's `nvidia.com/gpu` capacity while
reporting `0/0` for `SH`, `SL`, and `PT`:

```bash
kubectl get instancetypes
kubectl get instancetype gpustack--nvidia-h100-80gb-hbm3-linux-amd64 \
  -o jsonpath='{.status.detail.allocatorMode}{"\n"}'
```

Captured output:

```text
NAME                                          ENTRANCE                          UNIT(CPU/RAM)/STORAGE   ACCELERATOR(EX/SH/SL/PT)   CPU       PHASE
gpustack--generic-linux-amd64                 gpustack-fnv64-3b93966fd73eb9ec   1/2Gi/100Gi             0/0 0/0 0/0 0/0            128/260   Active
gpustack--nvidia-h100-80gb-hbm3-linux-amd64   gpustack-fnv64-e4768a65ca0ce96b   12/192Gi/100Gi          8/16 0/0 0/0 0/0           0/0       Active
```

```text
External
```

Each GPU `Node` still gets a `Devices` ledger and, on *RDMA*-capable hosts, continues to advertise
`device.gpustack.ai/rdma` and `device.gpustack.ai/rdma.shared` because
`deviceManager.allocator.rdma.enabled` defaults to `true`.

### Step 5: Launch SSH GPU Instance

Unified single-container `gpustack-sshd` stages into `main` via an init container without needing
GPUStack's `.visibility` device plugin, so accelerated SSH `Instance`s run directly on `External`
pools. Create an SSH key `Secret` and save `external-ssh-instance.yaml`:

```bash
ssh-keygen -t ed25519 -N '' -f /tmp/ext-ssh-key
kubectl -n default create secret generic ext-ssh-pubkey \
  --from-file=authorized_keys=/tmp/ext-ssh-key.pub
```

```yaml
apiVersion: worker.gpustack.ai/v1
kind: Instance
metadata:
  name: ext-gpu-ssh
  namespace: default
spec:
  type: gpustack--nvidia-h100-80gb-hbm3-linux-amd64
  image: nvcr.io/nvidia/cuda:12.4.1-base-ubuntu22.04
  command:
    - sleep
    - "3600"
  sshPublicKey:
    name: ext-ssh-pubkey
  resources:
    accelerator: "1"
  volume:
    ephemeral:
      capacity: 10Gi
```

Apply `external-ssh-instance.yaml`, wait for `1/1 Running`, and connect over SSH to confirm whole
GPU access inside the SSH session:

```bash
kubectl apply -f external-ssh-instance.yaml
kubectl -n default wait --for=jsonpath='{.status.phase}'=Ready instance/ext-gpu-ssh --timeout=180s
kubectl -n default get pod ext-gpu-ssh
kubectl -n default port-forward pod/ext-gpu-ssh 2222:22 &
PF_PID=$!
sleep 2
ssh -i /tmp/ext-ssh-key -o IdentitiesOnly=yes -o StrictHostKeyChecking=no -p 2222 root@127.0.0.1 \
  'nvidia-smi --query-gpu=name,memory.total --format=csv,noheader'
kill "${PF_PID}"
```

Captured output:

```text
NAME          READY   STATUS    RESTARTS   AGE
ext-gpu-ssh   1/1     Running   0          25s
```

```text
NVIDIA H100 80GB HBM3, 81559 MiB
```

Delete `ext-gpu-ssh` before reconfiguring `node-h100-b` for shared pooling in Step 6:

```bash
kubectl -n default delete instance ext-gpu-ssh
```

## External shared pools

### Step 6: Enable Pattern A sharing

Pattern A lets exclusive whole-card `Node`s (`nvidia.com/gpu`) and shared time-sliced `Node`s
(`nvidia.com/gpu.shared` at 10 shares per card) coexist in one `InstanceType` pool. Keep
`node-h100-a` on `exclusive`, switch `node-h100-b` to `pattern-a-10`, and enable Pattern A in Helm:

```bash
kubectl cordon node-h100-b
kubectl drain node-h100-b --ignore-daemonsets --delete-emptydir-data
kubectl label node node-h100-b nvidia.com/device-plugin.config=pattern-a-10 --overwrite
kubectl uncordon node-h100-b

helm upgrade gpustack-operator gpustack/gpustack-operator \
  --namespace gpustack-system \
  --set global.manufacturers.nvidia.allocator.enabled=false \
  --set global.manufacturers.nvidia.allocator.external.shared.enabled=true \
  --set global.manufacturers.nvidia.allocator.external.shared.resourceName=nvidia.com/gpu.shared \
  --wait --timeout 8m
```

Kubelet retains a stale `nvidia.com/gpu` entry in `Node.status.capacity` for up to 5 minutes after
a device plugin drops a resource. During that grace window GPUStack fails `node-h100-b` closed with
`AmbiguousExternalResources`; once kubelet clears the stale key, inspect both `Node`s and the pool:

```bash
kubectl get nodes -o custom-columns=NAME:.metadata.name,EX:.status.allocatable.'nvidia\.com/gpu',SH:.status.allocatable.'nvidia\.com/gpu\.shared'
kubectl get instancetypes
```

Captured output:

```text
NAME          EX       SH
node-cpu      <none>   <none>
node-h100-a   8        0
node-h100-b   0        80
```

```text
NAME                                          ENTRANCE                          UNIT(CPU/RAM)/STORAGE   ACCELERATOR(EX/SH/SL/PT)   CPU       PHASE
gpustack--generic-linux-amd64                 gpustack-fnv64-3b93966fd73eb9ec   1/2Gi/100Gi             0/0 0/0 0/0 0/0            128/260   Active
gpustack--nvidia-h100-80gb-hbm3-linux-amd64   gpustack-fnv64-e4768a65ca0ce96b   12/192Gi/100Gi          8/8 80/80 0/0 0/0          0/0       Active
```

`EX` reports `8/8` from `node-h100-a` and `SH` reports `80/80` from `node-h100-b` in one unified
pool.

### Step 7: Run exclusive and shared

Submit one whole-card `Pod` (`nvidia.com/gpu: "1"`) and one 12-share `Pod`
(`nvidia.com/gpu.shared: "12"`, exceeding the 8 physical GPUs on one host) to the pool's
`LocalQueue` (`ENTRANCE` from Step 6). Save `pattern-a-workloads.yaml`:

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: ext-whole-card
  namespace: default
  labels:
    kueue.x-k8s.io/queue-name: gpustack-fnv64-e4768a65ca0ce96b
spec:
  restartPolicy: Never
  containers:
    - name: main
      image: nvcr.io/nvidia/cuda:12.4.1-base-ubuntu22.04
      command:
        - sleep
        - "300"
      resources:
        limits:
          nvidia.com/gpu: "1"
---
apiVersion: v1
kind: Pod
metadata:
  name: ext-shared-12
  namespace: default
  labels:
    kueue.x-k8s.io/queue-name: gpustack-fnv64-e4768a65ca0ce96b
spec:
  restartPolicy: Never
  containers:
    - name: main
      image: nvcr.io/nvidia/cuda:12.4.1-base-ubuntu22.04
      command:
        - sleep
        - "300"
      resources:
        limits:
          nvidia.com/gpu.shared: "12"
```

Apply `pattern-a-workloads.yaml` and confirm whole-card traffic routes to `node-h100-a` while
shared traffic routes to `node-h100-b`:

```bash
kubectl apply -f pattern-a-workloads.yaml
kubectl -n default get pod ext-whole-card ext-shared-12 -o wide
```

Captured output:

```text
NAME             READY   STATUS    RESTARTS   AGE   NODE
ext-whole-card   1/1     Running   0          15s   node-h100-a
ext-shared-12    1/1     Running   0          15s   node-h100-b
```

Delete both `Pod`s before testing Pattern B:

```bash
kubectl -n default delete pod ext-whole-card ext-shared-12
```

### Step 8: Switch to Pattern B

Use Pattern B when every external GPU `Node` advertises 10 time-sliced shares directly under
`nvidia.com/gpu` (`renameByDefault` omitted). Drain both GPU `Node`s, apply `pattern-b-10`, and
leave `allocator.external.shared.resourceName` empty:

```bash
kubectl cordon node-h100-a node-h100-b
kubectl drain node-h100-a --ignore-daemonsets --delete-emptydir-data
kubectl drain node-h100-b --ignore-daemonsets --delete-emptydir-data
kubectl label node node-h100-a node-h100-b nvidia.com/device-plugin.config=pattern-b-10 --overwrite
kubectl uncordon node-h100-a node-h100-b

helm upgrade gpustack-operator gpustack/gpustack-operator \
  --namespace gpustack-system \
  --set global.manufacturers.nvidia.allocator.enabled=false \
  --set global.manufacturers.nvidia.allocator.external.shared.enabled=true \
  --set global.manufacturers.nvidia.allocator.external.shared.resourceName="" \
  --wait --timeout 8m
```

Verify that `InstanceType` exposes a shared-only pool (`EX=0/0`, `SH=80/160`) and Kueue maps
`nvidia.com/gpu` to `160000` credits (`0.1` card):

```bash
kubectl get instancetypes
kubectl -n gpustack-system get cm kueue-manager-config -o yaml | grep -A4 'input: nvidia.com/gpu$'
```

Captured output:

```text
NAME                                          ENTRANCE                          UNIT(CPU/RAM)/STORAGE   ACCELERATOR(EX/SH/SL/PT)   CPU       PHASE
gpustack--generic-linux-amd64                 gpustack-fnv64-3b93966fd73eb9ec   1/2Gi/100Gi             0/0 0/0 0/0 0/0            128/260   Active
gpustack--nvidia-h100-80gb-hbm3-linux-amd64   gpustack-fnv64-e4768a65ca0ce96b   12/192Gi/100Gi          0/0 80/160 0/0 0/0         0/0       Active
```

```yaml
      - input: nvidia.com/gpu
        outputs:
          credits.gpustack.ai/nvidia: "160000"
        strategy: Replace
```

Under Pattern B, standalone Kueue `Pod`s requesting `nvidia.com/gpu.shared` are rewritten to
`nvidia.com/gpu`, while `Job`, `Deployment`, and other controller templates must request
`nvidia.com/gpu` directly ([External shared mapping](/gpustack-operator/v0.14.0-rc1/docs/getting-started/vendor-prerequisites/index.md#external-shared-mapping)).

## Cleanup

Remove demo workloads and the SSH key `Secret`, and revert `nvidia.com/device-plugin.config` to
`exclusive` if keeping the cluster for whole-card workloads:

```bash
kubectl -n default delete instance ext-gpu-ssh --ignore-not-found
kubectl -n default delete pod ext-whole-card ext-shared-12 --ignore-not-found
kubectl -n default delete secret ext-ssh-pubkey --ignore-not-found
rm -f /tmp/ext-ssh-key /tmp/ext-ssh-key.pub
```

When switching back from Pattern B to whole-card external mode, drain GPU `Node`s and revert
`nvidia-device-plugin` to `exclusive` (`replicas: 1`) before or alongside setting
`allocator.external.shared.enabled=false`.

## Limitations

- **No logical slicing or GPUStack MIG**: `.sliced*` and `.partitioned*` requests are rejected on
  `External` pools; vendor-managed MIG resources (`nvidia.com/mig-*`) are not modeled as GPUStack
  partitioning pools.
- **Fixed 10-share contract**: External shared mode assumes 10 shares per physical card. Fewer
  advertised shares report `ExternalCapacityDegraded=True` (`PartialExternalSharedCapacity`), while
  more than `10 × physicalCards` cap usable shares at `10 × physicalCards` with
  `ExternalCapacityWarning=True` (`ExternalSharedCapacityOverAdvertised`).
- **No distinct-card spread guarantee**: Multi-share external requests count total free shares on a
  node; `nvidia-device-plugin` may place multiple shares onto the same physical GPU.
- **No whole-card workloads on Pattern B**: Whole-card `Instance`, `ModelDeployment`, and
  `ModelDeploymentForger` submissions are rejected on shared-only (`EX == 0 && SH > 0`) pools.

## Troubleshooting

| Symptom | Cause | Action |
|---|---|---|
| `nvidia-device-plugin` schedules zero `Pod`s | `Node` carries `nvidia.com/gpu.deploy.operands=false` | Remove `nvidia.com/gpu.deploy.operands-` on each GPU `Node` and wait for GPU Operator to reconcile. |
| `nvidia-device-plugin` ignores `rename:` or `resources:` | Upstream `k8s-device-plugin` ignores `sharing.timeSlicing.resources[].rename` and custom `resources` fields | Use `sharing.timeSlicing.renameByDefault: true` so NVIDIA advertises `nvidia.com/gpu.shared`. |
| `Devices` reports `AmbiguousExternalResources` | Both `nvidia.com/gpu` and `nvidia.com/gpu.shared` appear on one `Node` (including kubelet's 5-minute stale `Capacity` grace window) | Wait up to 5 minutes after switching plugin profiles, or verify only one config profile targets the `Node`. |
| `Devices` reports `DrainRequired` | Un-drained `Pod`s from the prior allocator remain on the `Node` | Drain those `Pod`s before switching between `Managed` and `External` allocators ([Mode switching runbook](/gpustack-operator/v0.14.0-rc1/docs/getting-started/vendor-prerequisites/index.md#mode-switching-runbook)). |
| `Job` stays `Pending` in Kueue with a flavor or topology assignment failure | `Job` template requested `nvidia.com/gpu.shared` under Pattern B or a custom Pattern A resource name | Request `nvidia.com/gpu` (Pattern B) or the configured custom `resourceName` (Pattern A) directly in controller templates. |
| No GPU `InstanceType`s appear | `deviceManager.enabled=false` omitted `device-manager` `DaemonSet`s | Keep `deviceManager.enabled=true` and disable only `deviceManager.allocator.accelerator.enabled` or `global.manufacturers.<mfr>.allocator.enabled`. |

---

**See also** — [Vendor Prerequisites](/gpustack-operator/v0.14.0-rc1/docs/getting-started/vendor-prerequisites/index.md#external-plugin-reuse)
(external allocator switches, shared mapping, and drain runbook) ·
[Installation Modes](/gpustack-operator/v0.14.0-rc1/docs/operate/installation-modes/index.md#configuration) (component opt-in and
opt-out switches) · [Accelerator Requests](/gpustack-operator/v0.14.0-rc1/docs/modules/devices/requests/index.md) (resource keys and
request rules)

**Next** → [Heterogeneous Devices Walkthrough](/gpustack-operator/v0.14.0-rc1/docs/walkthroughs/devices/scheduling/index.md) — explore GPUStack managed logical
slicing, node opt-out, and custom `InstanceType`s.
