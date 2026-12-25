#!/usr/bin/env bash

set -o errexit
set -o nounset
set -o pipefail

chart_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)"
repo_root="$(cd "${chart_dir}/../../.." && pwd -P)"
helm_bin="${HELM_BIN:-helm}"
tmp_dir="$(mktemp -d)"
trap 'rm -rf "${tmp_dir}"' EXIT

function render() {
  "${helm_bin}" template gpustack-operator "${chart_dir}" --kube-version 1.33.0 "$@"
}

# 1. Verify all four per-module Grafana dashboard JSON files parse cleanly, bind to uid: prometheus,
#    have unique UIDs, and reference only exported Device Manager metrics with valid label filters.
python3 - \
  "${chart_dir}/files/dashboards/forger-live-observability.json" \
  "${chart_dir}/files/dashboards/devices-observability.json" \
  "${chart_dir}/files/dashboards/instances-observability.json" \
  "${chart_dir}/files/dashboards/rdma-observability.json" \
  "${repo_root}/pkg/devicemanager/exporter/collector.go" \
  "${repo_root}/pkg/devicemanager/exporter/rdma_collector.go" <<'PY'
import json, os, re, sys

forger_path, devices_path, instances_path, rdma_path, collector_path, rdma_collector_path = sys.argv[1:7]

def load_dashboard(path):
    assert os.path.isfile(path), f"missing dashboard file: {path}"
    with open(path, "r", encoding="utf-8") as f:
        return json.load(f)

def iter_leaf_panels(doc):
    for p in doc.get("panels", []):
        if p.get("type") == "row":
            for child in p.get("panels", []):
                yield child
        else:
            yield p

# Parse exported gpustack_* metric families from collector.go and rdma_collector.go.
ns_map = {
    "_Namespace": "gpustack_instance_",
    "_CollectorNamespace": "gpustack_instance_metrics_collector_",
    "_CapabilityNamespace": "gpustack_",
    "_NodeAcceleratorNamespace": "gpustack_accelerator_",
    "_NodeAcceleratorPartitionNamespace": "gpustack_accelerator_partition_",
    "_RDMANamespace": "gpustack_rdma_",
}
exported_metrics = set()
for src_path in (collector_path, rdma_collector_path):
    with open(src_path, "r", encoding="utf-8") as f:
        src = f.read()
    for m in re.finditer(r'prometheus\.NewDesc\(\s*(_[A-Za-z]*Namespace)\s*\+\s*"([^"]+)"', src):
        prefix = ns_map.get(m.group(1))
        assert prefix is not None, f"unknown namespace constant in {src_path}: {m.group(1)}"
        exported_metrics.add(prefix + m.group(2))

assert exported_metrics, "failed to extract exported metric families from collectors"

rdma_exported = {m for m in exported_metrics if m.startswith("gpustack_rdma_")}
expected_rdma_metrics = {
    "gpustack_rdma_port_info",
    "gpustack_rdma_port_state",
    "gpustack_rdma_link_down_total",
    "gpustack_rdma_pcs_symbol_errors_total",
    "gpustack_rdma_fec_corrected_bits_total",
    "gpustack_rdma_fec_corrected_blocks_total",
    "gpustack_rdma_fec_uncorrectable_blocks_total",
    "gpustack_rdma_port_rcv_errors_total",
    "gpustack_rdma_port_xmit_discards_total",
    "gpustack_rdma_excessive_buffer_overrun_errors_total",
    "gpustack_rdma_np_cnp_sent_total",
    "gpustack_rdma_rp_cnp_handled_total",
    "gpustack_rdma_out_of_buffer_total",
    "gpustack_rdma_rx_bytes_total",
    "gpustack_rdma_tx_bytes_total",
}
assert rdma_exported == expected_rdma_metrics, (
    f"RDMA metric family mismatch: missing={expected_rdma_metrics - rdma_exported}, extra={rdma_exported - expected_rdma_metrics}"
)

forger = load_dashboard(forger_path)
devices = load_dashboard(devices_path)
instances = load_dashboard(instances_path)
rdma = load_dashboard(rdma_path)

expected_uids = {
    forger_path: "gpustack-forger-live-observability",
    devices_path: "gpustack-devices-observability",
    instances_path: "gpustack-instances-observability",
    rdma_path: "gpustack-rdma-observability",
}
seen_uids = set()
for path, doc in [(forger_path, forger), (devices_path, devices), (instances_path, instances), (rdma_path, rdma)]:
    uid = doc.get("uid")
    assert uid == expected_uids[path], f"{path}: expected uid {expected_uids[path]}, got {uid}"
    assert uid not in seen_uids, f"duplicate uid: {uid}"
    seen_uids.add(uid)
    assert doc.get("id") is None, f"{path}: id must be null, got {doc.get('id')}"
    assert doc.get("schemaVersion") == 39, f"{path}: expected schemaVersion 39, got {doc.get('schemaVersion')}"

assert rdma.get("title") == "GPUStack RDMA Networking", f"rdma: unexpected title {rdma.get('title')}"

# 1a. Existing Forger dashboard invariants.
forger_panels = list(iter_leaf_panels(forger))
assert forger_panels, "forger dashboard must contain at least one panel"
gated_titles = {
    "Forging",
    "Promoting",
    "Below SLO",
    "Sandbox Best Speedup",
    "Forging Time",
    "Total Tokens",
    "Total Cost",
    "Fleet",
    "Evolution",
    "Forging Kernels",
    "Forging Spend",
    "SLO TTFT (ms)",
    "SLO ITL (ms)",
    "Serving Goodput",
    "Speedup & Hits",
    "LLM Speed (tok/s)",
    "Cumulative Phase Time",
    "Warnings",
}
instant_titles = {
    "Forging",
    "Promoting",
    "Below SLO",
    "Sandbox Best Speedup",
    "Forging Time",
    "Total Tokens",
    "Total Cost",
    "Fleet",
    "Evolution",
    "Forging Kernels",
    "Warnings",
}
seen_titles = set()
for p in forger_panels:
    title = p.get("title")
    seen_titles.add(title)
    assert p["datasource"]["uid"] == "prometheus", title
    for t in p.get("targets", []):
        assert t["datasource"]["uid"] == "prometheus", title
        expr = t.get("expr")
        assert isinstance(expr, str) and expr.strip(), title
        assert "gpustack_forger_role_info" in expr, f"{title}/{t.get('refId')} must gate on live gpustack_forger_role_info"
        if title in instant_titles:
            assert t.get("instant") is True, f"{title}/{t.get('refId')} must use instant query"

assert gated_titles.issubset(seen_titles), f"missing expected panels: {gated_titles - seen_titles}"
for var in forger.get("templating", {}).get("list", []):
    q = var.get("query", {}).get("query", "")
    assert "gpustack_forger_role_info" in q, var.get("name")
    assert q.startswith("query_result("), f"template var {var.get('name')} must use instant query_result()"

# 1b. Devices, Instances & RDMA dashboard invariants.
metric_re = re.compile(r'\bgpustack_[a-z0-9_]+\b')
collector_selector_re = re.compile(
    r'\bgpustack_instance_metrics_collector_(?:success|duration_seconds)\s*\{([^}]*)\}'
)
forbidden_collector_labels = {"node", "manufacturer", "namespace", "model", "id", "mode", "instance_name"}

for label, doc, required_vars in [
    ("devices", devices, {"node", "manufacturer", "model", "device"}),
    ("instances", instances, {"namespace", "node", "mode", "instance_name"}),
    ("rdma", rdma, {"node", "adapter", "link_layer"}),
]:
    leaf_panels = list(iter_leaf_panels(doc))
    assert leaf_panels, f"{label} dashboard must contain at least one panel"
    collapsed_rows = [
        p for p in doc.get("panels", [])
        if p.get("type") == "row" and p.get("collapsed") is True and p.get("panels")
    ]
    assert collapsed_rows, f"{label} dashboard must include a collapsed Diagnostics row with nested panels"

    var_names = set()
    for var in doc.get("templating", {}).get("list", []):
        var_names.add(var.get("name"))
        assert var.get("datasource", {}).get("uid") == "prometheus", f"{label} var {var.get('name')} datasource"
        q = var.get("query", {})
        qstr = q.get("query", "") if isinstance(q, dict) else str(q)
        assert qstr.strip(), f"{label} var {var.get('name')} empty query"
        for metric in metric_re.findall(qstr):
            assert metric in exported_metrics, f"{label} var {var.get('name')} references unknown metric {metric}"
    assert required_vars.issubset(var_names), f"{label} missing template vars: {required_vars - var_names}"

    referenced = set()
    for p in leaf_panels:
        title = p.get("title")
        assert p.get("datasource", {}).get("uid") == "prometheus", f"{label}/{title} datasource"
        targets = p.get("targets", [])
        assert targets, f"{label}/{title} has no targets"
        for t in targets:
            assert t.get("datasource", {}).get("uid") == "prometheus", f"{label}/{title}/{t.get('refId')} datasource"
            expr = t.get("expr")
            assert isinstance(expr, str) and expr.strip(), f"{label}/{title}/{t.get('refId')} empty expr"
            for metric in metric_re.findall(expr):
                assert metric in exported_metrics, f"{label}/{title} references unknown metric {metric}"
                referenced.add(metric)
            for sel in collector_selector_re.findall(expr):
                for bad in forbidden_collector_labels:
                    assert not re.search(rf'\b{bad}\s*=~?', sel), (
                        f"{label}/{title} filters collector metric by unsupported label '{bad}': {expr}"
                    )

    assert referenced, f"{label} dashboard must reference gpustack_* metrics"
    if label == "rdma":
        assert referenced == expected_rdma_metrics, (
            f"rdma dashboard must cover all 15 RDMA metric families; missing={expected_rdma_metrics - referenced}, extra={referenced - expected_rdma_metrics}"
        )

# 1c. GPU Instances dashboard must gate Instance count, dropdowns, and host curves on accelerator-backed Instances with $mode.
for var in instances.get("templating", {}).get("list", []):
    name = var.get("name")
    qstr = var.get("query", {}).get("query", "")
    assert "gpustack_instance_accelerator_unhealthy" in qstr, (
        f"instances var {name} must query accelerator-backed series: {qstr}"
    )
    if name == "instance_name":
        assert 'mode=~"$mode"' in qstr, f"instances var {name} must honor $mode filter: {qstr}"

mode_gated_titles = {"Instances", "CPU Usage (millicores)", "Host RAM (MiB)", "Storage (MiB)"}
seen_mode_gated = set()
for p in iter_leaf_panels(instances):
    title = p.get("title")
    if title in mode_gated_titles:
        seen_mode_gated.add(title)
        for t in p.get("targets", []):
            expr = t.get("expr", "")
            assert "gpustack_instance_accelerator_unhealthy" in expr and 'mode=~"$mode"' in expr, (
                f"instances/{title}/{t.get('refId')} must gate on gpustack_instance_accelerator_unhealthy with mode=~\"$mode\": {expr}"
            )
assert seen_mode_gated == mode_gated_titles, f"missing expected mode-gated panels: {mode_gated_titles - seen_mode_gated}"

# 1d. RDMA dashboard invariants: template vars from gpustack_rdma_port_info, deduplicated group_left joins,
#     three distinct FEC metrics, and no synthetic vector(0) fallbacks on counters.
for var in rdma.get("templating", {}).get("list", []):
    qstr = var.get("query", {}).get("query", "")
    assert "gpustack_rdma_port_info" in qstr, (
        f"rdma var {var.get('name')} must query gpustack_rdma_port_info: {qstr}"
    )

fec_metrics = {
    "gpustack_rdma_fec_corrected_bits_total",
    "gpustack_rdma_fec_corrected_blocks_total",
    "gpustack_rdma_fec_uncorrectable_blocks_total",
}
seen_fec_metrics = set()
group_left_join_re = re.compile(
    r'on\s*\(\s*node\s*,\s*adapter\s*,\s*port\s*,\s*link_layer\s*\)\s*'
    r'group_left\s*\([^)]*\)\s*'
    r'topk\s+by\s*\(\s*node\s*,\s*adapter\s*,\s*port\s*,\s*link_layer\s*\)\s*\(\s*1\s*,\s*gpustack_rdma_port_info\b'
)
for p in iter_leaf_panels(rdma):
    title = p.get("title")
    for t in p.get("targets", []):
        expr = t.get("expr", "")
        if "gpustack_rdma_port_info" in expr and ("group_left" in expr or "group_right" in expr or "on (" in expr or "on(" in expr):
            matches = group_left_join_re.findall(expr)
            assert len(matches) == expr.count("gpustack_rdma_port_info"), (
                f"rdma/{title}/{t.get('refId')} must deduplicate every joined gpustack_rdma_port_info RHS via "
                f"topk by (node, adapter, port, link_layer) (1, gpustack_rdma_port_info...) and join on "
                f"(node, adapter, port, link_layer): {expr}"
            )
        if "_total" in expr:
            assert "vector(0)" not in expr, (
                f"rdma/{title}/{t.get('refId')} must not wrap counters in vector(0): {expr}"
            )
        expr_fec = [m for m in fec_metrics if m in expr]
        assert len(expr_fec) <= 1, (
            f"rdma/{title}/{t.get('refId')} must keep FEC metrics strictly separate, found {expr_fec}"
        )
        seen_fec_metrics.update(expr_fec)

assert seen_fec_metrics == fec_metrics, f"rdma dashboard missing FEC metrics: {fec_metrics - seen_fec_metrics}"
PY

# 2. Default render must emit ZERO Prometheus or Grafana workloads/resources and NO Prometheus rule in device-manager NetworkPolicy.
disabled="$(render)"
if grep -Fq 'Source: gpustack-operator/templates/monitoring/' <<<"${disabled}"; then
  echo "default render unexpectedly emitted standalone monitoring resources" >&2
  exit 1
fi

disabled_np="$(render --set deviceManager.networkPolicy.enabled=true)"
if grep -Fq 'app.kubernetes.io/component: prometheus' <<<"${disabled_np}"; then
  echo "default render with deviceManager.networkPolicy.enabled=true unexpectedly admitted prometheus" >&2
  exit 1
fi

# 3. Opt-in render must emit Prometheus v3.5.1 (scraping worker + device-manager) and Grafana 12.2.4
#    with four separate per-module dashboard ConfigMaps mounted at /etc/dashboards/{forger,devices,instances,rdma}.
enabled="$(render --set observability.standaloneMonitoring.enabled=true)"
for needle in \
  'Source: gpustack-operator/templates/monitoring/prometheus-deployment.yaml' \
  'Source: gpustack-operator/templates/monitoring/grafana-deployment.yaml' \
  'image: prom/prometheus:v3.5.1' \
  'image: grafana/grafana:12.2.4' \
  'scheme: https' \
  'honor_labels: false' \
  'kubernetes_sd_configs:' \
  'role: endpoints' \
  'kind: Role' \
  'kind: RoleBinding' \
  'uid: prometheus' \
  'path: /etc/dashboards' \
  'foldersFromFilesStructure: true' \
  'gpustack-forger-live-observability' \
  'gpustack-devices-observability' \
  'gpustack-instances-observability' \
  'gpustack-rdma-observability'; do
  if ! grep -Fq "${needle}" <<<"${enabled}"; then
    echo "opt-in render missing expected fragment: ${needle}" >&2
    exit 1
  fi
done

enabled_file="${tmp_dir}/enabled.yaml"
printf '%s\n' "${enabled}" >"${enabled_file}"
python3 - "${enabled_file}" <<'PY'
import re, sys

with open(sys.argv[1], "r", encoding="utf-8") as f:
    rendered = f.read()
docs = [d.strip() for d in rendered.split("\n---\n") if d.strip()]

def find_doc(source_suffix, name_exact=None):
    matches = []
    for d in docs:
        if f"# Source: gpustack-operator/{source_suffix}" in d:
            if name_exact is None or re.search(rf'(?m)^\s*name:\s*{re.escape(name_exact)}\s*$', d):
                matches.append(d)
    return matches

# 3a. Verify Prometheus scrape jobs for both worker and device-manager.
prom_cms = find_doc("templates/monitoring/prometheus-configmap.yaml")
assert len(prom_cms) == 1, f"expected 1 prometheus ConfigMap, got {len(prom_cms)}"
prom_cm = prom_cms[0]

worker_split = prom_cm.split("- job_name: gpustack-operator-worker", 1)
assert len(worker_split) == 2, "missing gpustack-operator-worker scrape job"
dm_split = worker_split[1].split("- job_name: gpustack-operator-device-manager", 1)
assert len(dm_split) == 2, "missing gpustack-operator-device-manager scrape job"
dm_job = dm_split[1]

for needle in [
    "scheme: https",
    "metrics_path: /metrics",
    "honor_labels: false",
    "insecure_skip_verify: true",
    "role: endpoints",
    "regex: gpustack-operator-device-manager",
    "regex: https",
]:
    assert needle in dm_job, f"device-manager scrape job missing: {needle}"
for forbidden in ["authorization:", "ca_file:", "gpustack.ai/manufacturer"]:
    assert forbidden not in dm_job, f"device-manager scrape job must not contain: {forbidden}"

# 3b. Verify 4 separate per-module Grafana dashboard ConfigMaps, each well under 1 MiB.
grafana_cms = find_doc("templates/monitoring/grafana-configmap.yaml")
cm_names = {}
for cm in grafana_cms:
    m = re.search(r'(?m)^  name:\s*(\S+)\s*$', cm)
    assert m, f"ConfigMap missing metadata.name:\n{cm[:200]}"
    cm_names[m.group(1)] = cm

expected_dash_cms = {
    "gpustack-operator-grafana-dashboards-forger": "forger-live-observability.json:",
    "gpustack-operator-grafana-dashboards-devices": "devices-observability.json:",
    "gpustack-operator-grafana-dashboards-instances": "instances-observability.json:",
    "gpustack-operator-grafana-dashboards-rdma": "rdma-observability.json:",
}
assert "gpustack-operator-grafana-dashboards" not in cm_names, "legacy combined dashboards ConfigMap must be replaced"
for cm_name, key in expected_dash_cms.items():
    assert cm_name in cm_names, f"missing Grafana dashboard ConfigMap: {cm_name}"
    body = cm_names[cm_name]
    assert key in body, f"ConfigMap {cm_name} missing key {key}"
    # Ensure disjointness: none of the other dashboard keys appear in this ConfigMap.
    for other_cm, other_key in expected_dash_cms.items():
        if other_cm != cm_name:
            assert other_key not in body, f"ConfigMap {cm_name} must not contain {other_key}"
    size_bytes = len(body.encode("utf-8"))
    assert size_bytes < 512 * 1024, f"ConfigMap {cm_name} too large ({size_bytes} bytes)"

# 3c. Verify Grafana Deployment mounts the 4 ConfigMaps at /etc/dashboards/{forger,devices,instances,rdma}.
graf_deps = find_doc("templates/monitoring/grafana-deployment.yaml")
assert len(graf_deps) == 1, f"expected 1 grafana Deployment, got {len(graf_deps)}"
graf_dep = graf_deps[0]
for mod in ("forger", "devices", "instances", "rdma"):
    assert f"name: dashboards-{mod}" in graf_dep, f"missing volume/mount dashboards-{mod}"
    assert f"mountPath: /etc/dashboards/{mod}" in graf_dep, f"missing mountPath /etc/dashboards/{mod}"
    assert f"name: gpustack-operator-grafana-dashboards-{mod}" in graf_dep, f"missing ConfigMap ref for {mod}"
PY

# 3d. When deviceManager.enabled=false, Prometheus must omit the device-manager scrape job.
no_dm="$(render \
  --set observability.standaloneMonitoring.enabled=true \
  --set deviceManager.enabled=false)"
if ! grep -Fq 'job_name: gpustack-operator-worker' <<<"${no_dm}"; then
  echo "render with deviceManager.enabled=false lost worker scrape job" >&2
  exit 1
fi
if grep -Fq 'job_name: gpustack-operator-device-manager' <<<"${no_dm}"; then
  echo "render with deviceManager.enabled=false unexpectedly emitted device-manager scrape job" >&2
  exit 1
fi

# 4. Global image registry / namespace / pullPolicy / pullSecrets (object and string forms) must reach standalone monitoring images.
mirrored="$(render \
  --set observability.standaloneMonitoring.enabled=true \
  --set global.imageRegistry=reg.local \
  --set global.imageNamespace=mirror \
  --set global.imagePullPolicy=Always \
  --set global.imagePullSecrets[0].name=mirror-pull-secret)"
for needle in \
  'image: reg.local/mirror/prometheus:v3.5.1' \
  'image: reg.local/mirror/grafana:12.2.4' \
  'name: mirror-pull-secret'; do
  if ! grep -Fq "${needle}" <<<"${mirrored}"; then
    echo "mirrored opt-in render missing expected fragment: ${needle}" >&2
    exit 1
  fi
done

string_secret="$(render \
  --set node-feature-discovery.enabled=false \
  --set observability.standaloneMonitoring.enabled=true \
  --set global.imagePullSecrets[0]=string-pull-secret)"
if ! grep -Fq -- '- name: string-pull-secret' <<<"${string_secret}"; then
  echo "string global.imagePullSecrets entry was not rendered as LocalObjectReference" >&2
  exit 1
fi

# 5. TLS guard: insecureSkipVerify=false without caConfigMapName must fail template rendering.
if render \
  --set observability.standaloneMonitoring.enabled=true \
  --set observability.standaloneMonitoring.prometheus.insecureSkipVerify=false >/dev/null 2>&1; then
  echo "expected render failure when insecureSkipVerify=false and caConfigMapName is empty" >&2
  exit 1
fi

# 6. Custom CA, retention, and anonymousAuth=false must render cleanly, and device-manager must
#    still use insecure_skip_verify: true without ca_file or authorization.
hardened="$(render \
  --set observability.standaloneMonitoring.enabled=true \
  --set observability.standaloneMonitoring.prometheus.insecureSkipVerify=false \
  --set observability.standaloneMonitoring.prometheus.caConfigMapName=worker-ca \
  --set observability.standaloneMonitoring.prometheus.retention=7d \
  --set observability.standaloneMonitoring.grafana.anonymousAuth=false)"
for needle in \
  'ca_file: /etc/prometheus/ca/ca.crt' \
  'insecure_skip_verify: false' \
  '--storage.tsdb.retention.time=7d' \
  'value: "false"'; do
  if ! grep -Fq -- "${needle}" <<<"${hardened}"; then
    echo "hardened opt-in render missing expected fragment: ${needle}" >&2
    exit 1
  fi
done
if grep -Fq 'GF_AUTH_ANONYMOUS_ORG_ROLE' <<<"${hardened}"; then
  echo "anonymousAuth=false unexpectedly rendered GF_AUTH_ANONYMOUS_ORG_ROLE" >&2
  exit 1
fi

hardened_file="${tmp_dir}/hardened.yaml"
printf '%s\n' "${hardened}" >"${hardened_file}"
python3 - "${hardened_file}" <<'PY'
import sys

with open(sys.argv[1], "r", encoding="utf-8") as f:
    rendered = f.read()
docs = [d.strip() for d in rendered.split("\n---\n") if d.strip()]
prom_cms = [d for d in docs if "# Source: gpustack-operator/templates/monitoring/prometheus-configmap.yaml" in d]
assert len(prom_cms) == 1
prom_cm = prom_cms[0]

worker_job, dm_job = prom_cm.split("- job_name: gpustack-operator-worker", 1)[1].split(
    "- job_name: gpustack-operator-device-manager", 1
)
assert "ca_file: /etc/prometheus/ca/ca.crt" in worker_job, "worker job missing ca_file"
assert "insecure_skip_verify: false" in worker_job, "worker job must set insecure_skip_verify: false"
assert "authorization:" in worker_job, "worker job missing authorization"

assert "insecure_skip_verify: true" in dm_job, "device-manager job must keep insecure_skip_verify: true"
assert "insecure_skip_verify: false" not in dm_job, "device-manager job must never set insecure_skip_verify: false"
assert "ca_file:" not in dm_job, "device-manager job must not set ca_file"
assert "authorization:" not in dm_job, "device-manager job must not set authorization"
PY

# 7. Device Manager NetworkPolicy must auto-admit standalone Prometheus on custom securePort.
np_enabled="$(render \
  --set observability.standaloneMonitoring.enabled=true \
  --set deviceManager.networkPolicy.enabled=true \
  --set deviceManager.securePort=33443)"

np_enabled_file="${tmp_dir}/np-enabled.yaml"
printf '%s\n' "${np_enabled}" >"${np_enabled_file}"
python3 - "${np_enabled_file}" <<'PY'
import re, sys

with open(sys.argv[1], "r", encoding="utf-8") as f:
    rendered = f.read()
docs = [d.strip() for d in rendered.split("\n---\n") if d.strip()]
nps = [d for d in docs if "# Source: gpustack-operator/templates/device-manager/networkpolicy.yaml" in d]
assert len(nps) == 1, f"expected 1 device-manager NetworkPolicy, got {len(nps)}"
np = nps[0]

for needle in [
    "app.kubernetes.io/component: prometheus",
    "app.kubernetes.io/name: gpustack-operator-prometheus",
    "port: 33443",
]:
    assert needle in np, f"device-manager NetworkPolicy missing: {needle}"

# Verify the Prometheus ingress rule specifically binds TCP port 33443.
prom_idx = np.index("app.kubernetes.io/component: prometheus")
tail = np[prom_idx:]
assert re.search(r'ports:\s*\n\s*-\s*protocol:\s*TCP\s*\n\s*port:\s*33443\b', tail), (
    "Prometheus NetworkPolicy rule missing TCP port 33443"
)
PY

# 8. Device Manager telemetry & topology opt-out flags across both hardware and mock DaemonSets.
function check_dm_optout_flags() {
  local dm_mode="$1"
  shift
  local dm_extra_sets=("$@")

  local dm_default
  dm_default="$(render ${dm_extra_sets[@]+"${dm_extra_sets[@]}"} --show-only templates/device-manager/daemonset.yaml)"
  for forbidden_flag in "--no-accelerator-metrics" "--no-interface-metrics" "--no-topology"; do
    if grep -Fq -- "${forbidden_flag}" <<<"${dm_default}"; then
      echo "default ${dm_mode} device-manager unexpectedly emitted ${forbidden_flag}" >&2
      exit 1
    fi
  done

  local val_path expected_flag dm_toggled dm_count flag_count flag_line tail_line
  for pair in \
    "deviceManager.metrics.accelerator.enabled=false:--no-accelerator-metrics" \
    "deviceManager.metrics.interface.enabled=false:--no-interface-metrics" \
    "deviceManager.topology.enabled=false:--no-topology"; do
    val_path="${pair%%:*}"
    expected_flag="${pair#*:}"
    dm_toggled="$(render ${dm_extra_sets[@]+"${dm_extra_sets[@]}"} \
      --set "${val_path}" \
      --set "deviceManager.extraArgs[0]=--custom-tail-arg" \
      --show-only templates/device-manager/daemonset.yaml)"
    dm_count="$(grep -c '^kind: DaemonSet$' <<<"${dm_toggled}")"
    flag_count="$(grep -c -- "^            - ${expected_flag}\$" <<<"${dm_toggled}")"
    if [[ "${dm_count}" -eq 0 ]] || [[ "${flag_count}" -ne "${dm_count}" ]]; then
      echo "${dm_mode} device-manager with ${val_path}: expected ${dm_count} occurrences of '${expected_flag}', got ${flag_count}" >&2
      exit 1
    fi
    flag_line="$(grep -n -F -m1 -- "- ${expected_flag}" <<<"${dm_toggled}" | cut -d: -f1)"
    tail_line="$(grep -n -F -m1 -- "- --custom-tail-arg" <<<"${dm_toggled}" | cut -d: -f1)"
    if [[ "${flag_line}" -ge "${tail_line}" ]]; then
      echo "${dm_mode} device-manager: ${expected_flag} must appear before extraArgs" >&2
      exit 1
    fi
  done
}

check_dm_optout_flags "hardware"
check_dm_optout_flags "mock" --set "deviceManager.mock.enabled=true" --set "deviceManager.mock.configMapName=mock-devices"

echo "test-standalone-monitoring: OK"
