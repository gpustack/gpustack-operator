---
name: gpustack-operator-overview
description: "A guided tour of the GPUStack Operator codebase — its architecture, where things live, and its naming conventions. Use when onboarding, or when asking where something lives."
---

# GPUStack Operator — Code Overview

A Kubernetes operator that turns raw node hardware into a Kueue-based scheduling chain for
accelerators (GPU/NPU/TPU), built on Node Feature Discovery (NFD) + Kueue.

## Architecture in brief

The `gpustack-operator` binary has these subcommands: `worker` (control plane, [pkg/worker](../../../pkg/worker/)),
`device-manager` (one DaemonSet per manufacturer, [pkg/devicemanager](../../../pkg/devicemanager/)),
`model-manager` (per-node CSI plugin for model weights and kernels, [pkg/modelmanager](../../../pkg/modelmanager/)),
`model-transfer` (remote weight source broker, [pkg/modeltransfer](../../../pkg/modeltransfer/)),
`model-forger` (hidden `ForgeSandbox` helper subcommands, [pkg/modelforger](../../../pkg/modelforger/)) and
`worker-gateway` (fleet view across clusters, [pkg/workergateway](../../../pkg/workergateway/)). A separate static `CGO_ENABLED=0` binary, `gpustack-forge-step`
([cmd/gpustack-forge-step](../../../cmd/gpustack-forge-step/), backed by
[pkg/modelforger/step](../../../pkg/modelforger/step/)), wraps `forge-runner` and
`forge-verifier` with PID 1 signal forwarding (staged read-only in `External` mode and invoked
directly from `/usr/bin/gpustack-forge-step` in `Mock` mode). A second static `CGO_ENABLED=0`
binary, `gpustack-sshd` ([cmd/gpustack-sshd](../../../cmd/gpustack-sshd/), backed by
[pkg/sshserver](../../../pkg/sshserver/)), ships in the minimal `FROM scratch` `ssh-server`
staging image and runs inside SSH-enabled `Instance` `main` containers via `stage-ssh-server`
`initContainer` staging and `lifecycle.postStart`.

**Device chain.** NFD labels nodes. The Device Manager records accelerators and NICs in a per-node
`Devices` ledger. The worker derives per-card capacity labels from it
([pkg/nodefeature](../../../pkg/nodefeature/) is the label algebra) and materializes Kueue
`ResourceFlavor`, `ClusterQueue` (one isolated queue per pool) and `LocalQueue`, plus the
`AcceleratorType` and `InstanceType` CRDs, gated per card by an `AdmissionCheck`. Vendor runtime
bindings in [binding/](../../../binding/) are generated from [gen/binding/](../../../gen/binding/);
slicing preload libraries in [csrc/](../../../csrc/) are hand-written.

**Serving chain.** The same controller directory, `pkg/worker/controllers/worker/`, groups by
filename prefix. `node_*` and `topology_source_*` place workloads; `instance_*` runs `Instance`s;
`model_*` delivers weights; `kv_cache_*` shares cache. `model_deployment_*` serves models: render,
rollout, router, scaler, forger, elastic resize, runtime control. Supporting packages: `pkg/modelforger`,
`pkg/modelkernelkey`, `pkg/worker/kvcache`,
`pkg/worker/scaling`, `pkg/worker/runtimecontrol`, `pkg/worker/elasticengine`, and
[engine-sentinel/python](../../../engine-sentinel/python/), staged into engine `Pod`s.

[architecture.md](../../../docs/getting-started/architecture.md) is the one-page version: the
scheduling chain, the life of a sliced-GPU request, and the vocabulary.

## Routing

Load [the module map](../../../docs/README.md#module-map) and read the entry that owns the task;
each entry lists its guides, owning specs, code entry points, related modules and skills.
Capability entries: [Heterogeneous Devices](../../../docs/README.md#heterogeneous-devices),
[RDMA Networking](../../../docs/README.md#rdma-networking),
[Topology](../../../docs/README.md#topology),
[KV Cache](../../../docs/README.md#kv-cache),
[Model Delivery](../../../docs/README.md#model-delivery),
[Model Deployment](../../../docs/README.md#model-deployment) and
[GPU Instances](../../../docs/README.md#gpu-instances). Shared task entries:
[API Changes](../../../docs/README.md#api-changes),
[Installation](../../../docs/README.md#installation) and
[Development](../../../docs/README.md#development).

Then load only the deep page the task needs, from the entry's Guides field. For code changes, the
build, lint, test and codegen commands are in
[development.md](../../../docs/contribute/development.md); writing or updating any documentation
page is the `gpustack-operator-docs` skill. Every page is listed in
[docs/README.md](../../../docs/README.md).

### Grafana dashboard inventory

Eight independent per-module Grafana dashboards ship under
`deploy/gpustack-operator/chart/files/dashboards/` and are provisioned by seven separate
`ConfigMap`s into
`/etc/dashboards/{forger,devices,instances,rdma,kv-cache,model-deployment,model-delivery}`
(`foldersFromFilesStructure: true`, datasource `uid: prometheus`; see
[observability.md](../../../docs/operate/observability.md) and
[monitoring templates](../../../deploy/gpustack-operator/chart/templates/monitoring/)):

| Folder | Owning module | Dashboard UID | ConfigMap | Source JSON |
|---|---|---|---|---|
| `forger` | [Model Deployment](../../../docs/README.md#model-deployment) | `gpustack-forger-live-observability` | `<grafana-fullname>-dashboards-forger` | [forger-live-observability.json](../../../deploy/gpustack-operator/chart/files/dashboards/forger-live-observability.json) |
| `devices` | [Heterogeneous Devices](../../../docs/README.md#heterogeneous-devices) | `gpustack-devices-observability` | `<grafana-fullname>-dashboards-devices` | [devices-observability.json](../../../deploy/gpustack-operator/chart/files/dashboards/devices-observability.json) |
| `instances` | [GPU Instances](../../../docs/README.md#gpu-instances) | `gpustack-instances-observability` | `<grafana-fullname>-dashboards-instances` | [instances-observability.json](../../../deploy/gpustack-operator/chart/files/dashboards/instances-observability.json) |
| `rdma` | [RDMA Networking](../../../docs/README.md#rdma-networking) | `gpustack-rdma-observability` | `<grafana-fullname>-dashboards-rdma` | [rdma-observability.json](../../../deploy/gpustack-operator/chart/files/dashboards/rdma-observability.json) |
| `kv-cache` | [KV Cache](../../../docs/README.md#kv-cache) | `gpustack-kv-cache-observability` | `<grafana-fullname>-dashboards-kv-cache` | [kv-cache-observability.json](../../../deploy/gpustack-operator/chart/files/dashboards/kv-cache-observability.json) |
| `model-deployment` | [Model Deployment](../../../docs/README.md#model-deployment) | `gpustack-model-deployment-observability` | `<grafana-fullname>-dashboards-model-deployment` | [model-deployment-observability.json](../../../deploy/gpustack-operator/chart/files/dashboards/model-deployment-observability.json) |
| `model-deployment` | [Model Deployment](../../../docs/README.md#model-deployment) | `gpustack-model-deployment-pd-observability` | `<grafana-fullname>-dashboards-model-deployment` | [model-deployment-pd-observability.json](../../../deploy/gpustack-operator/chart/files/dashboards/model-deployment-pd-observability.json) |
| `model-delivery` | [Model Delivery](../../../docs/README.md#model-delivery) | `gpustack-model-delivery-observability` | `<grafana-fullname>-dashboards-model-delivery` | [model-manager-observability.json](../../../deploy/gpustack-operator/chart/files/dashboards/model-manager-observability.json) |

## Contributor invariants

- Manufacturers: nvidia, amd, ascend, cambricon, hygon, iluvatar, metax, mthreads, thead.
- **Kueue object names**: `ResourceFlavor` is `gpustack--${gKey}[--${aKey}]-${os}-${arch}-${count}`
  with suffix `c` (CPU) or `d` (accelerated); the `--` separator is deliberate because the keys
  contain single dashes. Never hand-derive a pool queue name: `formatNodeFlavorName` and
  `CanonicalPoolQueueName` in `pkg/nodefeature/helper.go` are the single source. An
  `AcceleratorType` and its `InstanceType`s share one pool `ClusterQueue`.
- **LocalQueue names**: `gpustack-fnv64-<fnv64a-hash>` — always 31 chars (the full ClusterQueue
  name goes in the `schedule.gpustack.ai/queue` annotation).
- **Label domains**: `feature.gpustack.ai/` (CPU/PCI facts), `acceleratable.feature.gpustack.ai/`
  (device models + `.sliced.*` / `.partitioned.*` capacities), `general.feature.gpustack.ai/`
  (CPU-only capacity), `credits.gpustack.ai/<mfr>` (Kueue quota resource), `topology.gpustack.ai/`
  (region/zone/rack), `device.gpustack.ai/` (extended resources). `schedule.gpustack.ai/` and
  `note.gpustack.ai/` carry long names and unit specs as annotations; controllers add their own
  `<kind>.gpustack.ai/` families. `gpustack.ai/managed=true` marks an onboarded node;
  `gpustack.ai/controlled` is the `systemmeta.Lock` finalizer on owned resources.
- **63-char rule**: Kubernetes label *values* cap at 63 chars — names that exceed it live in
  annotations, not labels. Always check when generating a name that flows into a label value.
- **Build-constrained files**: `_linux.go` / `_other.go` split platform-specific code.
- **Generated files**: anything matching `zz_generated.*`, `generated.pb.go`, `generated.proto` is
  generated — never hand-edit; edit the source types and run the `gpustack-operator-generate` skill.
- Reconcilers under `controllers/worker/` are unit-tested with the controller-runtime fake client
  (`sigs.k8s.io/controller-runtime/pkg/client/fake`), registering the same field indexers the
  controller uses via `WithIndex` — see the `*_test.go` beside each reconciler.
