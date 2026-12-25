# Observability

GPUStack Operator exposes Prometheus metrics from the `worker` control plane and per-node Device
Managers, and ships three per-module Grafana dashboards. Enable the standalone monitoring stack for
development or integrate an external Prometheus and Grafana stack in production.

## Contents

- [Grafana dashboards](#grafana-dashboards)
- [Accelerator metric semantics](#accelerator-metric-semantics)
- [Standalone monitoring stack](#standalone-monitoring-stack)
- [External monitoring integration](#external-monitoring-integration)

## Grafana dashboards

The Helm chart ships three independent dashboard JSON files under
`deploy/gpustack-operator/chart/files/dashboards/` and provisions them through three separate
`ConfigMap`s into `/etc/dashboards/{forger,devices,instances}` (`foldersFromFilesStructure: true`,
Prometheus datasource `uid: prometheus`).

| Module | Title | UID | Folder | ConfigMap suffix | Source file | Purpose |
|---|---|---|---|---|---|---|
| Forger | `GPUStack ModelDeploymentForger Live Observability` | `gpustack-forger-live-observability` | `forger` | `-dashboards-forger` | [forger-live-observability.json](https://github.com/gpustack/gpustack-operator/blob/950a1bf3ed67959a8a7de0afe4b3d698ff25beb4/deploy/gpustack-operator/chart/files/dashboards/forger-live-observability.json) | Live `ForgeSandbox` build jobs, queue and phase latency, kernel cache hit/miss rates, and Forger controller diagnostics from `gpustack-operator-worker` `/metrics`. |
| Heterogeneous Devices | `GPUStack Heterogeneous Devices` | `gpustack-devices-observability` | `devices` | `-dashboards-devices` | [devices-observability.json](https://github.com/gpustack/gpustack-operator/blob/950a1bf3ed67959a8a7de0afe4b3d698ff25beb4/deploy/gpustack-operator/chart/files/dashboards/devices-observability.json) | Fleet-to-single-device visibility across physical accelerators (`gpustack_accelerator_*`), hardware partitions (`Partitioned`, `gpustack_accelerator_partition_*`), logical slices (`Sliced`), and collapsible collector, capability, and health diagnostics for `ModelDeployment`, `Instance`, and idle `Node`s. |
| GPU Instances | `GPUStack GPU Instances` | `gpustack-instances-observability` | `instances` | `-dashboards-instances` | [instances-observability.json](https://github.com/gpustack/gpustack-operator/blob/950a1bf3ed67959a8a7de0afe4b3d698ff25beb4/deploy/gpustack-operator/chart/files/dashboards/instances-observability.json) | Per-`Instance` fleet overview and single-`Instance` drilldown across CPU, host RAM, ephemeral storage, and accelerator usage (`gpustack_instance_*`) for `Exclusive`, `Shared`, `Sliced` (including `> 100%` over-cap alerts), and `Partitioned` modes, plus collapsible exporter and capability diagnostics. |

Each dashboard `ConfigMap` uses the prefix `<grafana-fullname>` (for example,
`gpustack-operator-grafana-dashboards-forger`).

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

### Node metric families

<!-- Keep synchronized with pkg/devicemanager/exporter/collector.go and the node accelerator table in instances-metrics.md. -->

Each Device Manager exposes node-level physical accelerator and live partition gauges on `/metrics`
(HTTPS port `32443` by default):

| Family prefix | Labels | Gauges | Omission rule |
|---|---|---|---|
| `gpustack_accelerator_` | `node`, `manufacturer`, `id`, `index`, `model`, `mig_enabled` | `memory_total_mib`, `memory_used_mib`, `memory_utilization_percent`, `cores_utilization_percent`, `temperature_celsius`, `power_usage_watts`, `unhealthy` | `cores_utilization_percent` is omitted when `mig_enabled="true"`. |
| `gpustack_accelerator_partition_` | `node`, `manufacturer`, `parent_id`, `index`, `id`, `gpu_instance_id`, `model` | `memory_total_mib`, `memory_used_mib`, `memory_utilization_percent`, `cores_utilization_percent`, `temperature_celsius`, `power_usage_watts`, `unhealthy` | `cores_utilization_percent` is omitted when unmeasured. |

## Standalone monitoring stack

Standalone monitoring is disabled by default (`observability.standaloneMonitoring.enabled=false`) so
production clusters keep their own Prometheus and Grafana stack without port or lifecycle
conflicts.

### Enabling standalone monitoring

Enable Prometheus `3.5.1` and Grafana `12.2.4` with the three per-module dashboards preloaded:

```bash
helm upgrade gpustack-operator deploy/gpustack-operator/chart \
  --namespace gpustack-system \
  --reuse-values \
  --set observability.standaloneMonitoring.enabled=true
```

To require login instead of anonymous `Viewer` access in Grafana, add
`--set observability.standaloneMonitoring.grafana.anonymousAuth=false`.

- **Worker scrape job**: Scrapes `gpustack-operator-worker` over HTTPS (`:443`, `/metrics`) with a
  Bearer token. Set `observability.standaloneMonitoring.prometheus.insecureSkipVerify=false` and
  `observability.standaloneMonitoring.prometheus.caConfigMapName` to verify a custom worker CA.
- **Device Manager scrape job**: Scrapes `gpustack-operator-device-manager` endpoints over HTTPS
  (`:32443`, `/metrics`) with `insecure_skip_verify: true` and no Bearer token because Device Manager
  serves ephemeral self-signed certificates.
- **Automatic `NetworkPolicy` admission**: When both `deviceManager.networkPolicy.enabled=true` and
  `observability.standaloneMonitoring.enabled=true` are set, the chart automatically admits
  standalone Prometheus `Pod`s on `deviceManager.securePort` (default `32443`).

### Accessing dashboards

Forward the standalone Grafana or Prometheus `Service` locally (`gpustack-operator-grafana` and
`gpustack-operator-prometheus` when installed with release name `gpustack-operator`, or
`<fullname>-grafana` and `<fullname>-prometheus` for custom release names):

```bash
kubectl -n gpustack-system port-forward svc/gpustack-operator-grafana 3000:3000
kubectl -n gpustack-system port-forward svc/gpustack-operator-prometheus 9090:9090
```

## External monitoring integration

### Scrape configuration

Configure an external Prometheus instance to scrape both HTTPS `/metrics` targets in the operator
namespace (`gpustack-system` by default):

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
```

Use `role: endpoints` for Device Manager so Prometheus scrapes every per-node `Pod` directly on
`deviceManager.securePort` (`32443`), and keep `honor_labels: false` so exposed `node` and
`instance_name` labels never collide with Prometheus target labels.

### Scraper network policy

When `deviceManager.networkPolicy.enabled=true` restricts port `32443`, admit your external
Prometheus scraper `Pod`s through `deviceManager.networkPolicy.scrapers`:

```yaml
deviceManager:
  networkPolicy:
    enabled: true
    scrapers:
      - namespaceSelector:
          matchLabels:
            kubernetes.io/metadata.name: monitoring
```

### Dashboard JSON import

Import the three JSON files from `deploy/gpustack-operator/chart/files/dashboards/` into your
external Grafana instance and configure a Prometheus datasource with `uid: prometheus`:

- [forger-live-observability.json](https://github.com/gpustack/gpustack-operator/blob/950a1bf3ed67959a8a7de0afe4b3d698ff25beb4/deploy/gpustack-operator/chart/files/dashboards/forger-live-observability.json)
- [devices-observability.json](https://github.com/gpustack/gpustack-operator/blob/950a1bf3ed67959a8a7de0afe4b3d698ff25beb4/deploy/gpustack-operator/chart/files/dashboards/devices-observability.json)
- [instances-observability.json](https://github.com/gpustack/gpustack-operator/blob/950a1bf3ed67959a8a7de0afe4b3d698ff25beb4/deploy/gpustack-operator/chart/files/dashboards/instances-observability.json)

---

**See also** — [Installation Modes](/gpustack-operator/main/docs/operate/installation-modes/index.md) (chart deployment switches) · [Heterogeneous Devices](/gpustack-operator/main/docs/modules/devices/index.md) (device discovery and MIG operations) · [GPU Instance Operations](/gpustack-operator/main/docs/modules/instances/operations/index.md) (`Instance` metrics subresource and exporter isolation) · [Model Deployment Forger](/gpustack-operator/main/docs/modules/model-deployment/forger/index.md) (Forger metrics and progress)

**Next** → [High Availability Operations](/gpustack-operator/main/docs/operate/high-availability/index.md) — configure control-plane replicas and disruption budgets.
