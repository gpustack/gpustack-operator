# Observability

GPUStack Operator exposes Prometheus metrics from `worker`, Device Managers, Model Manager,
managed `KVCacheBackend` leaders, and `ModelDeployment` workloads, and ships eight per-module
Grafana dashboards across seven folders. Enable standalone monitoring for development, integrate
an external stack in production, or disable collectors when external exporters run on your cluster.

## Contents

- [Grafana dashboards](#grafana-dashboards)
- [Telemetry and topology controls](#telemetry-and-topology-controls)
- [Accelerator metric semantics](#accelerator-metric-semantics)
- [RDMA port metrics](#rdma-port-metrics)
- [Prometheus alerting rules](#prometheus-alerting-rules)
- [Standalone monitoring stack](#standalone-monitoring-stack)
- [External monitoring integration](#external-monitoring-integration)

## Grafana dashboards

The Helm chart ships eight independent dashboard JSON files under
`deploy/gpustack-operator/chart/files/dashboards/` and provisions them through seven separate
`ConfigMap`s into
`/etc/dashboards/{forger,devices,instances,rdma,kv-cache,model-deployment,model-delivery}`
(`foldersFromFilesStructure: true`, Prometheus datasource `uid: prometheus`).

| Module | Title | UID | Folder | ConfigMap suffix | Source file | Purpose |
|---|---|---|---|---|---|---|
| Forger | `GPUStack ModelDeploymentForger Live Observability` | `gpustack-forger-live-observability` | `forger` | `-dashboards-forger` | [forger-live-observability.json](https://github.com/gpustack/gpustack-operator/blob/3446d1b0cf1fbb828a4d203f6bedca7888a9f518/deploy/gpustack-operator/chart/files/dashboards/forger-live-observability.json) | Live per-target telemetry (`ForgeSandbox` build jobs, queue and phase latency, kernel cache hit/miss rates, budget/cost gauges) plus cluster-wide Controller Totals (`sum by` across HA workers) from `gpustack-operator-worker` `/metrics`. |
| Heterogeneous Devices | `GPUStack Heterogeneous Devices` | `gpustack-devices-observability` | `devices` | `-dashboards-devices` | [devices-observability.json](https://github.com/gpustack/gpustack-operator/blob/3446d1b0cf1fbb828a4d203f6bedca7888a9f518/deploy/gpustack-operator/chart/files/dashboards/devices-observability.json) | Fleet-to-single-device visibility across physical accelerators (`gpustack_accelerator_*`), hardware partitions (`Partitioned`, `gpustack_accelerator_partition_*`, including parent-card temperature and power), logical slices (`Sliced`), and collapsible collector, capability, and health diagnostics for `ModelDeployment`, `Instance`, and idle `Node`s. |
| GPU Instances | `GPUStack GPU Instances` | `gpustack-instances-observability` | `instances` | `-dashboards-instances` | [instances-observability.json](https://github.com/gpustack/gpustack-operator/blob/3446d1b0cf1fbb828a4d203f6bedca7888a9f518/deploy/gpustack-operator/chart/files/dashboards/instances-observability.json) | Per-`Instance` fleet overview and single-`Instance` drilldown across CPU, host RAM, ephemeral storage, and accelerator usage (`gpustack_instance_*`) for `Exclusive`, `Shared`, `Sliced` (including `> 100%` over-cap alerts), and `Partitioned` modes, plus collapsible exporter and capability diagnostics. |
| RDMA Networking | `GPUStack RDMA Networking` | `gpustack-rdma-observability` | `rdma` | `-dashboards-rdma` | [rdma-observability.json](https://github.com/gpustack/gpustack-operator/blob/3446d1b0cf1fbb828a4d203f6bedca7888a9f518/deploy/gpustack-operator/chart/files/dashboards/rdma-observability.json) | Per-port Linux *RDMA* operational state, windowed link drops, *PCS* symbol errors, distinct *FEC* corrected bits/blocks and uncorrectable blocks, *RoCE* congestion, and RX/TX throughput (`gpustack_rdma_*`). |
| KV Cache | `GPUStack KV Cache` | `gpustack-kv-cache-observability` | `kv-cache` | `-dashboards-kv-cache` | [kv-cache-observability.json](https://github.com/gpustack/gpustack-operator/blob/3446d1b0cf1fbb828a4d203f6bedca7888a9f518/deploy/gpustack-operator/chart/files/dashboards/kv-cache-observability.json) | Managed Mooncake master DRAM and local disk-tier capacity, put rates, multi-tenant quota pressure, and attached `ModelDeployment` external prefix cache hit rates. |
| Model Deployment | `GPUStack Model Deployment` | `gpustack-model-deployment-observability` | `model-deployment` | `-dashboards-model-deployment` | [model-deployment-observability.json](https://github.com/gpustack/gpustack-operator/blob/3446d1b0cf1fbb828a4d203f6bedca7888a9f518/deploy/gpustack-operator/chart/files/dashboards/model-deployment-observability.json) | Serving fleet overview, request concurrency, token throughput, *time to first token (TTFT)*, *inter-token latency (ITL)*, and end-to-end request latency percentiles, KV cache utilization, prefix cache hit rates across vLLM and SGLang, and vLLM *time per output token (TPOT)* diagnostics. |
| Model Deployment | `GPUStack Model Deployment P/D & Routing` | `gpustack-model-deployment-pd` | `model-deployment` | `-dashboards-model-deployment` | [model-deployment-pd-observability.json](https://github.com/gpustack/gpustack-operator/blob/3446d1b0cf1fbb828a4d203f6bedca7888a9f518/deploy/gpustack-operator/chart/files/dashboards/model-deployment-pd-observability.json) | Disaggregated *prefill/decode (PD)* handoff queues, KV transfer latency and throughput, and managed router health, traffic, errors, and latency (`llm-d-router`, `vllm-router`, `sgl-router`, `sglang-gateway`). |
| Model Delivery | `GPUStack Model Delivery` | `gpustack-model-delivery-observability` | `model-delivery` | `-dashboards-model-delivery` | [model-manager-observability.json](https://github.com/gpustack/gpustack-operator/blob/3446d1b0cf1fbb828a4d203f6bedca7888a9f518/deploy/gpustack-operator/chart/files/dashboards/model-manager-observability.json) | Per-node `NodeModelStore` cache usage vs. capacity, Hub vs. Peer download throughput, CSI mount outcomes, materializations, publish latency, and garbage-collection reclaimed bytes (`gpustack_model_manager_*`). |

Each dashboard `ConfigMap` uses the prefix `<grafana-fullname>` (for example,
`gpustack-operator-grafana-dashboards-forger`). Both `ModelDeployment` dashboards share the
`-dashboards-model-deployment` `ConfigMap`.

Namespaced dashboards (`GPUStack ModelDeploymentForger Live Observability`, `GPUStack GPU Instances`,
`GPUStack KV Cache` workload panels, `GPUStack Model Deployment`, and
`GPUStack Model Deployment P/D & Routing`) group per-workload panels into repeating `namespace/name`
rows (`target_id`), while cluster-scoped dashboards (`Devices`, `RDMA Networking`, `Model Delivery`)
group by node or backend.

## Telemetry and topology controls

Three independent controls default to enabled so clusters running external exporters (such as DCGM
Exporter or vendor *RDMA* exporters) or pure device-plugin allocation can opt out without affecting
scheduling or allocation:

| Helm value | Default | `device-manager serve` flag | Default | Disables |
|---|---|---|---|---|
| `deviceManager.metrics.accelerator.enabled` | `true` | `--no-accelerator-metrics` | `false` | Periodic `MonitorAccelerator`, slice collection, kubelet `Instance` polling, and `gpustack_accelerator_*` / `gpustack_instance_*` metrics |
| `deviceManager.metrics.interface.enabled` | `true` | `--no-interface-metrics` | `false` | Periodic *RDMA* counter reads (sysfs and Generic Netlink `ethtool`) and all `gpustack_rdma_*` metrics |
| `deviceManager.topology.enabled` | `true` | `--no-topology` | `false` | Single-node accelerator interconnect topology and GPU/NPU-to-RDMA affinity probing (`devices/<node>/topology` returns empty lists) |

Across all three opt-outs, `DetectAccelerator`, `Allocator` device plugins, `feature.gpustack.ai/rdma.capable`
link gating, `DevicesRDMASelectionPolicy`, and `device.gpustack.ai/rdma*` allocation stay active.
Opting out via `--no-accelerator-metrics` omits `gpustack_instance_metrics_collector_*` gauges
completely and shifts hot-unplug/unhealthy re-detection from the 15s monitor tick to the periodic
detect floor.

## Accelerator metric semantics

### Whole-card utilization

Whole-card compute utilization on NVIDIA, T-Head, and Iluvatar reads `GetUtilizationRates().gpu`
directly without GPM sleep intervals, matching `nvidia-smi` and `DCGM_FI_DEV_GPU_UTIL`.

On MIG-enabled physical cards (NVIDIA and T-Head), whole-card compute utilization is skipped
(`migEnabled: true`, `coresUtilization: 0` in the monitor snapshot) and
`gpustack_accelerator_cores_utilization_percent` is omitted from Prometheus so fleet averages never
include synthetic zeros.

### Live MIG partitions

Live NVIDIA and T-Head MIG partitions measure compute utilization through a single batched,
rolling-sample GPM `SM_UTIL` pass per monitor tick. Both node-level
`gpustack_accelerator_partition_cores_utilization_percent` and per-`Instance`
`gpustack_instance_accelerator_cores_utilization_percent` (and `instances/<name>/metrics`) reuse
that sample pass, degrading gracefully when the host NVML or HGML driver lacks GPM support.

## RDMA port metrics

Device Manager exports 15 `gpustack_rdma_*` Prometheus metric families on `/metrics` (HTTPS port
`32443` by default) from an atomic in-memory snapshot with zero scrape-time I/O.

`gpustack_rdma_port_info` carries physical port metadata (`netdev`, `pci_bdf`, `rate_gbps`) and
`gpustack_rdma_port_state` carries link state (`0=UNKNOWN` through `5=ACTIVE_DEFER`). The 13
cumulative counter families share one immutable 4-label key per port; unsupported counters are
omitted rather than emitted as `0`. A Ready `device-manager` `Pod` per multi-vendor `Node` acts as
the single exporter so each physical port is emitted once.

## Prometheus alerting rules

Join counter alerts with `topk by (node, adapter, port, link_layer) (1, gpustack_rdma_port_info)`
on `(node, adapter, port, link_layer)` using `group_left(netdev, pci_bdf, rate_gbps)`. Deduplicating
the right-hand side prevents many-to-many join errors during 1-period multi-vendor exporter handovers:

```yaml
apiVersion: monitoring.coreos.com/v1
kind: PrometheusRule
metadata:
  name: gpustack-rdma-alerts
  namespace: gpustack-system
spec:
  groups:
    - name: gpustack.rdma
      rules:
        - alert: GPUStackNodeRDMALinkFlapping
          expr: |
            (
              increase(gpustack_rdma_link_down_total[15m]) >= 2
            )
            * on (node, adapter, port, link_layer)
              group_left(netdev, pci_bdf, rate_gbps)
              topk by (node, adapter, port, link_layer) (1, gpustack_rdma_port_info)
          for: 2m
          labels:
            severity: warning
          annotations:
            summary: "RDMA port {{ $labels.adapter }}:{{ $labels.port }} on {{ $labels.node }} is flapping"
            description: "Physical RDMA link {{ $labels.adapter }} port {{ $labels.port }} ({{ $labels.netdev }}, PCI {{ $labels.pci_bdf }}, {{ $labels.rate_gbps }} Gbps) recorded {{ $value | printf \"%.0f\" }} link-down transitions in 15m."
        - alert: GPUStackNodeRDMAUncorrectableFEC
          expr: |
            (
              increase(gpustack_rdma_fec_uncorrectable_blocks_total[5m]) > 0
            )
            * on (node, adapter, port, link_layer)
              group_left(netdev, pci_bdf, rate_gbps)
              topk by (node, adapter, port, link_layer) (1, gpustack_rdma_port_info)
          for: 2m
          labels:
            severity: critical
          annotations:
            summary: "RDMA port {{ $labels.adapter }}:{{ $labels.port }} on {{ $labels.node }} has uncorrectable FEC blocks"
            description: "Physical RDMA link {{ $labels.adapter }} port {{ $labels.port }} ({{ $labels.netdev }}, PCI {{ $labels.pci_bdf }}, {{ $labels.rate_gbps }} Gbps) recorded {{ $value | printf \"%.0f\" }} uncorrectable FEC blocks in 5m."
```

## Standalone monitoring stack

Standalone monitoring is disabled by default (`observability.standaloneMonitoring.enabled=false`) so
production clusters keep their own Prometheus and Grafana stack without port or lifecycle
conflicts.

### Enabling standalone monitoring

Enable Prometheus `3.5.1` and Grafana `12.2.4` with the eight per-module dashboards preloaded across
seven folders:

```bash
helm upgrade gpustack-operator deploy/gpustack-operator/chart \
  --namespace gpustack-system \
  --reuse-values \
  --set observability.standaloneMonitoring.enabled=true
```

To require login instead of anonymous `Viewer` access in Grafana, add
`--set observability.standaloneMonitoring.grafana.anonymousAuth=false`.

- **Worker scrape job (`gpustack-operator-worker`)**: Scrapes `gpustack-operator-worker` over HTTPS
  (`:443`, `/metrics`) with a Bearer token. Set
  `observability.standaloneMonitoring.prometheus.insecureSkipVerify=false` and
  `observability.standaloneMonitoring.prometheus.caConfigMapName` to verify a custom worker CA.
- **Device Manager scrape job (`gpustack-operator-device-manager`)**: Scrapes
  `gpustack-operator-device-manager` endpoints over HTTPS (`:32443`, `/metrics`) with a Bearer
  token and `insecure_skip_verify: true` because Device Manager serves ephemeral self-signed
  certificates.
- **Model Manager scrape job (`gpustack-operator-model-manager`)**: Scrapes
  `gpustack-operator-model-manager` endpoints over HTTPS (`:32444`, `/metrics`) with a Bearer
  token and `insecure_skip_verify: true` when `modelManager.enabled=true`, relabeling
  `__meta_kubernetes_endpoint_node_name` to `node`.
- **KV Cache Backend scrape job (`gpustack-operator-kv-cache-backend`)**: Discovers managed
  `KVCacheBackend` leader `Service`s (`app.kubernetes.io/name=kv-cache-backend`,
  `app.kubernetes.io/component=leader`) in the operator namespace only (`role: endpoints`, HTTP port
  `admin` `:9003`, `/metrics`), relabeling `app.kubernetes.io/instance` to `kv_cache_backend`.
  Scraping Ready endpoints targets only the active leader in HA mode; external backends are not
  auto-discovered.
- **Workload scrape job (`gpustack-operator-model-deployment`)**: Controlled by
  `observability.standaloneMonitoring.prometheus.scrapeWorkloads` (default `true`). When `true`,
  Prometheus gets cluster-wide read-only `get/list/watch` on `Pod`s and scrapes Running
  `ModelDeployment` engine and router `Pod`s (`prometheus.io/scrape="true"`). Set `scrapeWorkloads=false`
  to omit this job and restrict discovery to the operator namespace.
- **Automatic `NetworkPolicy` admission**: With `observability.standaloneMonitoring.enabled=true`,
  enabled `NetworkPolicy` resources (`worker`, `deviceManager`, `modelManager`, `kvCacheBackend`)
  admit standalone Prometheus `Pod`s on ports `31443`, `32443`, `32444`, and `9003` respectively.

### Accessing dashboards

Forward the standalone Grafana or Prometheus `Service` locally (`gpustack-operator-grafana` and
`gpustack-operator-prometheus` when installed with release name `gpustack-operator`, or
`<fullname>-grafana` and `<fullname>-prometheus` for custom release names):

```bash
kubectl -n gpustack-system port-forward svc/gpustack-operator-grafana 3000:3000
kubectl -n gpustack-system port-forward svc/gpustack-operator-prometheus 9090:9090
```

## External monitoring integration

### Metrics RBAC binding

`worker`, `device-manager`, and `model-manager` enforce Kubernetes `TokenReview` and
`SubjectAccessReview` (`nonResourceURLs: ["/metrics"]`, verb `get`) on `/metrics`. The Helm chart
installs a shared `<fullname>-metrics-reader` `ClusterRole` (`gpustack-operator-metrics-reader` for
release `gpustack-operator`) with zero default bindings.

Grant your external Prometheus `ServiceAccount` access directly through Helm values (which renders
a `ClusterRoleBinding` named `<fullname>-metrics-reader`):

```yaml
observability:
  metricsReader:
    subjects:
      - namespace: monitoring
        name: prometheus-k8s
```

If you manage RBAC outside the operator Helm release, create a `ClusterRoleBinding` referencing
`<fullname>-metrics-reader` directly:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: external-prometheus-gpustack-metrics
subjects:
  - kind: ServiceAccount
    name: prometheus-k8s
    namespace: monitoring
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: gpustack-operator-metrics-reader
```

### Scrape configuration

Configure an external Prometheus instance to scrape the operator targets in `gpustack-system` (or
your release namespace) and, optionally, `ModelDeployment` engine and router `Pod`s across
namespaces:

```yaml
scrape_configs:
  - job_name: gpustack-operator-worker
    scheme: https
    metrics_path: /metrics
    honor_labels: false
    authorization:
      type: Bearer
      credentials_file: /var/run/secrets/kubernetes.io/serviceaccount/token
    tls_config:
      server_name: gpustack-operator-worker.gpustack-system.svc
      insecure_skip_verify: true  # Replace with ca_file when verifying the worker CA.
    kubernetes_sd_configs:
      - role: endpoints
        namespaces:
          names:
            - gpustack-system
    relabel_configs:
      - source_labels:
          - __meta_kubernetes_service_name
        action: keep
        regex: gpustack-operator-worker
      - source_labels:
          - __meta_kubernetes_endpoint_port_name
        action: keep
        regex: https

  - job_name: gpustack-operator-device-manager
    scheme: https
    metrics_path: /metrics
    honor_labels: false
    authorization:
      type: Bearer
      credentials_file: /var/run/secrets/kubernetes.io/serviceaccount/token
    tls_config:
      insecure_skip_verify: true  # Device Manager serves ephemeral self-signed TLS certs.
    kubernetes_sd_configs:
      - role: endpoints
        namespaces:
          names:
            - gpustack-system
    relabel_configs:
      - source_labels:
          - __meta_kubernetes_service_name
        action: keep
        regex: gpustack-operator-device-manager
      - source_labels:
          - __meta_kubernetes_endpoint_port_name
        action: keep
        regex: https

  - job_name: gpustack-operator-model-manager
    scheme: https
    metrics_path: /metrics
    honor_labels: false
    authorization:
      type: Bearer
      credentials_file: /var/run/secrets/kubernetes.io/serviceaccount/token
    tls_config:
      insecure_skip_verify: true  # Model Manager TLS SANs match Service DNS names, not Pod IPs.
    kubernetes_sd_configs:
      - role: endpoints
        namespaces:
          names:
            - gpustack-system
    relabel_configs:
      - source_labels:
          - __meta_kubernetes_service_name
        action: keep
        regex: gpustack-operator-model-manager
      - source_labels:
          - __meta_kubernetes_endpoint_port_name
        action: keep
        regex: https
      - source_labels:
          - __meta_kubernetes_endpoint_node_name
        action: replace
        target_label: node

  - job_name: gpustack-operator-kv-cache-backend
    scheme: http
    metrics_path: /metrics
    honor_labels: false
    kubernetes_sd_configs:
      - role: endpoints
        namespaces:
          names:
            - gpustack-system
    relabel_configs:
      - source_labels:
          - __meta_kubernetes_service_label_app_kubernetes_io_name
        action: keep
        regex: kv-cache-backend
      - source_labels:
          - __meta_kubernetes_service_label_app_kubernetes_io_component
        action: keep
        regex: leader
      - source_labels:
          - __meta_kubernetes_endpoint_port_name
        action: keep
        regex: admin
      - source_labels:
          - __meta_kubernetes_service_label_app_kubernetes_io_instance
        action: replace
        target_label: kv_cache_backend

  - job_name: gpustack-operator-model-deployment
    honor_labels: false
    sample_limit: 50000
    body_size_limit: 10MB
    tls_config:
      insecure_skip_verify: true
    kubernetes_sd_configs:
      - role: pod
    relabel_configs:
      - source_labels:
          - __meta_kubernetes_pod_container_init
        action: drop
        regex: "true"
      - source_labels:
          - __meta_kubernetes_pod_phase
        action: drop
        regex: Pending|Succeeded|Failed|Unknown
      - source_labels:
          - __meta_kubernetes_pod_label_app_kubernetes_io_name
        action: keep
        regex: model-deployment
      - source_labels:
          - __meta_kubernetes_pod_annotation_prometheus_io_scrape
        action: keep
        regex: "true"
      - source_labels:
          - __meta_kubernetes_pod_annotation_prometheus_io_port
        action: keep
        regex: "^[0-9]+$"
      - source_labels:
          - __meta_kubernetes_pod_annotation_prometheus_io_path
        action: keep
        regex: "^/metrics$"
      - source_labels:
          - __meta_kubernetes_pod_annotation_prometheus_io_path
        action: replace
        regex: "(.+)"
        replacement: "$1"
        target_label: __metrics_path__
      - source_labels:
          - __meta_kubernetes_pod_annotation_prometheus_io_scheme
        action: keep
        regex: "^https?$"
      - source_labels:
          - __meta_kubernetes_pod_annotation_prometheus_io_scheme
        action: replace
        regex: "(https?)"
        replacement: "$1"
        target_label: __scheme__
      - source_labels:
          - __meta_kubernetes_pod_ip
          - __meta_kubernetes_pod_annotation_prometheus_io_port
        action: replace
        regex: '([^:]+);([0-9]+)'
        replacement: '$1:$2'
        target_label: __address__
      - source_labels:
          - __meta_kubernetes_pod_ip
          - __meta_kubernetes_pod_annotation_prometheus_io_port
        action: replace
        regex: '(.+:.+);([0-9]+)'
        replacement: '[$1]:$2'
        target_label: __address__
      - source_labels:
          - __meta_kubernetes_namespace
        action: replace
        target_label: namespace
      - source_labels:
          - __meta_kubernetes_pod_name
        action: replace
        target_label: pod
      - source_labels:
          - __meta_kubernetes_pod_node_name
        action: replace
        target_label: node
      - source_labels:
          - __meta_kubernetes_pod_label_app_kubernetes_io_instance
        action: replace
        target_label: model_deployment
      - source_labels:
          - __meta_kubernetes_pod_label_app_kubernetes_io_component
        action: replace
        target_label: role
      - source_labels:
          - __meta_kubernetes_pod_label_modeldeployment_gpustack_ai_role_kind
        action: replace
        target_label: role_kind
      - source_labels:
          - __meta_kubernetes_pod_label_modeldeployment_gpustack_ai_router
        action: replace
        target_label: router
    metric_relabel_configs:
      - source_labels:
          - __name__
        action: keep
        regex: '^(vllm:|sglang:|llm_d_epp_|vllm_router_|sgl_router_|smg_).*'
```

Use `role: endpoints` with Bearer token authentication for `worker` (`31443`), Device Manager
(`32443`), and Model Manager (`32444`), and `role: endpoints` over HTTP (`admin` port `9003`) for
managed `KVCacheBackend` leader `Service`s. Keep `honor_labels: false` on every job so workload
labels never collide with Prometheus target identity.

For `ModelDeployment` workloads, use `role: pod` with IPv4/IPv6 `__meta_kubernetes_pod_ip`
rewriting, `prometheus.io/path` restricted to `^/metrics$`, and `metric_relabel_configs`
allowlisting engine and router metric prefixes.

### Scraper network policy

`modelManager.networkPolicy.enabled` (`32444`) and `kvCacheBackend.networkPolicy.enabled`
(`KVCacheBackend` leader admin and `/metrics` port `9003`, leaving RPC port `50051` open) default
to `true`, while `deviceManager.networkPolicy.enabled` (`32443`) and `worker.networkPolicy.enabled`
(`31443`) default to `false`. Admit external Prometheus scraper `Pod`s through each component's
`scrapers` list.

When enabling `worker.networkPolicy`, configure `controlPlane` (or `extraIngress`) so
`kube-apiserver` webhooks and aggregated APIs stay reachable. Helm rejects
`worker.networkPolicy.enabled=true` when both `controlPlane` and `extraIngress` are empty:

```yaml
worker:
  networkPolicy:
    enabled: true
    controlPlane:
      - ipBlock:
          cidr: 10.0.0.0/8
    scrapers:
      - namespaceSelector:
          matchLabels:
            kubernetes.io/metadata.name: monitoring

kvCacheBackend:
  networkPolicy:
    enabled: true
    scrapers:
      - namespaceSelector:
          matchLabels:
            kubernetes.io/metadata.name: monitoring

modelManager:
  networkPolicy:
    enabled: true
    scrapers:
      - namespaceSelector:
          matchLabels:
            kubernetes.io/metadata.name: monitoring

deviceManager:
  networkPolicy:
    enabled: true
    scrapers:
      - namespaceSelector:
          matchLabels:
            kubernetes.io/metadata.name: monitoring
```

### Dashboard JSON import

Import the eight JSON files from `deploy/gpustack-operator/chart/files/dashboards/` into your
external Grafana instance and configure a Prometheus datasource with `uid: prometheus`:

- [forger-live-observability.json](https://github.com/gpustack/gpustack-operator/blob/3446d1b0cf1fbb828a4d203f6bedca7888a9f518/deploy/gpustack-operator/chart/files/dashboards/forger-live-observability.json)
- [devices-observability.json](https://github.com/gpustack/gpustack-operator/blob/3446d1b0cf1fbb828a4d203f6bedca7888a9f518/deploy/gpustack-operator/chart/files/dashboards/devices-observability.json)
- [instances-observability.json](https://github.com/gpustack/gpustack-operator/blob/3446d1b0cf1fbb828a4d203f6bedca7888a9f518/deploy/gpustack-operator/chart/files/dashboards/instances-observability.json)
- [rdma-observability.json](https://github.com/gpustack/gpustack-operator/blob/3446d1b0cf1fbb828a4d203f6bedca7888a9f518/deploy/gpustack-operator/chart/files/dashboards/rdma-observability.json)
- [kv-cache-observability.json](https://github.com/gpustack/gpustack-operator/blob/3446d1b0cf1fbb828a4d203f6bedca7888a9f518/deploy/gpustack-operator/chart/files/dashboards/kv-cache-observability.json)
- [model-deployment-observability.json](https://github.com/gpustack/gpustack-operator/blob/3446d1b0cf1fbb828a4d203f6bedca7888a9f518/deploy/gpustack-operator/chart/files/dashboards/model-deployment-observability.json)
- [model-deployment-pd-observability.json](https://github.com/gpustack/gpustack-operator/blob/3446d1b0cf1fbb828a4d203f6bedca7888a9f518/deploy/gpustack-operator/chart/files/dashboards/model-deployment-pd-observability.json)
- [model-manager-observability.json](https://github.com/gpustack/gpustack-operator/blob/3446d1b0cf1fbb828a4d203f6bedca7888a9f518/deploy/gpustack-operator/chart/files/dashboards/model-manager-observability.json)

---

**See also** — [Installation Modes](/gpustack-operator/v0.14.0-rc3/docs/operate/installation-modes/index.md) (chart deployment switches) · [Heterogeneous Devices](/gpustack-operator/v0.14.0-rc3/docs/modules/devices/index.md) (device discovery and MIG operations) · [GPU Instance Operations](/gpustack-operator/v0.14.0-rc3/docs/modules/instances/operations/index.md) (`Instance` metrics subresource and exporter isolation) · [KV Cache Backend](/gpustack-operator/v0.14.0-rc3/docs/modules/kv-cache/backend/index.md) (Mooncake leader and member operations) · [Model Store Operations](/gpustack-operator/v0.14.0-rc3/docs/modules/model-delivery/operations/index.md) (`NodeModelStore` cache operations) · [Model Deployment Forger](/gpustack-operator/v0.14.0-rc3/docs/modules/model-deployment/forger/index.md) (Forger metrics and progress)

**Next** → [High Availability Operations](/gpustack-operator/v0.14.0-rc3/docs/operate/high-availability/index.md) — configure control-plane replicas and disruption budgets.
