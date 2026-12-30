#!/usr/bin/env bash

set -o errexit
set -o nounset
set -o pipefail

chart_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)"
repo_root="$(cd "${chart_dir}/../../.." && pwd -P)"
helm_bin="${HELM_BIN:-helm}"
if ! python3 -c 'import yaml' 2>/dev/null; then
  echo "test-standalone-monitoring requires PyYAML (python3 module 'yaml')" >&2
  exit 2
fi
tmp_dir="$(mktemp -d)"
trap 'rm -rf "${tmp_dir}"' EXIT

function render() {
  "${helm_bin}" template gpustack-operator "${chart_dir}" --kube-version 1.33.0 "$@"
}

# 1. Verify all 8 per-module Grafana dashboard JSON files parse cleanly, bind to uid: prometheus,
#    have unique UIDs and panel IDs, non-overlapping 24-column gridPos layouts, and satisfy
#    module-specific PromQL and metric-coverage invariants.
python3 - \
  "${chart_dir}/files/dashboards" \
  "${repo_root}/pkg/devicemanager/exporter/collector.go" \
  "${repo_root}/pkg/devicemanager/exporter/rdma_collector.go" \
  "${repo_root}/pkg/worker/controllers/worker/model_deployment_forger_collector.go" \
  "${repo_root}/pkg/worker/controllers/worker/model_deployment_forger_metrics.go" \
  "${repo_root}/pkg/modelmanager/metrics/metrics.go" \
  "${repo_root}/pkg/worker/kvcache/mooncake/admin.go" \
  "${repo_root}/pkg/worker/kvcache/mooncake/tenant_metrics.go" <<'PY'
import glob, json, os, re, sys

(
    dash_dir,
    collector_path,
    rdma_collector_path,
    forger_collector_path,
    forger_metrics_path,
    model_manager_metrics_path,
    mooncake_admin_path,
    mooncake_tenant_path,
) = sys.argv[1:9]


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


def get_var_query(var):
    q = var.get("query", "")
    return q.get("query", "") if isinstance(q, dict) else str(q)


def check_grid_scope(panels, scope):
    rects = []
    for p in panels:
        gp = p.get("gridPos")
        title = p.get("title")
        assert isinstance(gp, dict), f"{scope}/{title}: missing gridPos"
        x, y, w, h = gp.get("x"), gp.get("y"), gp.get("w"), gp.get("h")
        assert all(isinstance(v, int) and not isinstance(v, bool) for v in (x, y, w, h)), (
            f"{scope}/{title}: gridPos coordinates must be ints, got {gp}"
        )
        assert x >= 0 and y >= 0 and w > 0 and h > 0 and x + w <= 24, (
            f"{scope}/{title}: gridPos out of 24-column bounds: {gp}"
        )
        rects.append((x, y, w, h, title))
    for i in range(len(rects)):
        x1, y1, w1, h1, t1 = rects[i]
        for j in range(i + 1, len(rects)):
            x2, y2, w2, h2, t2 = rects[j]
            overlaps = x1 < x2 + w2 and x2 < x1 + w1 and y1 < y2 + h2 and y2 < y1 + h1
            assert not overlaps, (
                f"{scope}: panel {t1!r} ({x1},{y1},{w1},{h1}) overlaps {t2!r} ({x2},{y2},{w2},{h2})"
            )


def strip_quoted(expr):
    return re.sub(r'"(?:\\.|[^"\\])*"', '""', expr)


def assert_engine_rank0_selectors(label, title, expr):
    unquoted = strip_quoted(expr)
    for m in re.finditer(r'\b(?:vllm|sglang):[a-zA-Z0-9_:]+\b', unquoted):
        rest = unquoted[m.end():].lstrip()
        assert rest.startswith("{"), (
            f"{label}/{title}: engine metric without selector block cannot enforce rank-0 filters: {expr}"
        )

    selectors = []
    for m in re.finditer(r'\b(?:vllm|sglang):[a-zA-Z0-9_:]+\s*\{([^}]*)\}', expr):
        selectors.append(m.group(1))
    for m in re.finditer(r'\{([^{}]*__name__\s*=~?\s*"[^"]*(?:vllm:|sglang:)[^"]*"[^{}]*)\}', expr):
        selectors.append(m.group(1))

    if "vllm:" in expr or "sglang:" in expr:
        assert selectors, f"{label}/{title}: failed to locate engine selector block in {expr}"
    for sel in selectors:
        for req in ('tp_rank=~"0|"', 'pp_rank=~"0|"', 'moe_ep_rank=~"0|"'):
            assert req in sel, f"{label}/{title}: engine selector missing {req}: {sel}"


def assert_vllm_external_prefix_excludes_decode(label, title, expr):
    if "vllm:external_prefix_cache_" not in expr:
        return
    matched = False
    for m in re.finditer(r'\bvllm:external_prefix_cache_[a-zA-Z0-9_]+\s*\{([^}]*)\}', expr):
        matched = True
        assert 'role_kind!="decode"' in m.group(1), (
            f"{label}/{title}: vllm:external_prefix_cache_* must exclude role_kind!=\"decode\": {expr}"
        )
    for m in re.finditer(r'\{([^{}]*__name__\s*=~?\s*"[^"]*vllm:external_prefix_cache_[^"]*"[^{}]*)\}', expr):
        matched = True
        assert 'role_kind!="decode"' in m.group(1), (
            f"{label}/{title}: vllm:external_prefix_cache_* must exclude role_kind!=\"decode\": {expr}"
        )
    assert matched, f"{label}/{title}: vllm:external_prefix_cache_* must carry a selector: {expr}"


# Verify exact set of 8 dashboard JSON files under files/dashboards/.
expected_uids = {
    "forger-live-observability.json": "gpustack-forger-live-observability",
    "devices-observability.json": "gpustack-devices-observability",
    "instances-observability.json": "gpustack-instances-observability",
    "rdma-observability.json": "gpustack-rdma-observability",
    "kv-cache-observability.json": "gpustack-kv-cache-observability",
    "model-deployment-observability.json": "gpustack-model-deployment-observability",
    "model-deployment-pd-observability.json": "gpustack-model-deployment-pd",
    "model-manager-observability.json": "gpustack-model-delivery-observability",
}
actual_files = {os.path.basename(p) for p in glob.glob(os.path.join(dash_dir, "*.json"))}
assert actual_files == set(expected_uids.keys()), (
    f"unexpected dashboard JSON set: missing={set(expected_uids.keys()) - actual_files}, "
    f"extra={actual_files - set(expected_uids.keys())}"
)

dashboards = {}
seen_uids = set()
for fname, expected_uid in expected_uids.items():
    path = os.path.join(dash_dir, fname)
    doc = load_dashboard(path)
    dashboards[fname] = doc

    uid = doc.get("uid")
    assert uid == expected_uid, f"{fname}: expected uid {expected_uid}, got {uid}"
    assert len(uid) <= 40, f"{fname}: uid {uid!r} exceeds Grafana 40-character limit ({len(uid)} chars)"
    assert uid not in seen_uids, f"duplicate uid: {uid}"
    seen_uids.add(uid)
    assert doc.get("id") is None, f"{fname}: id must be null, got {doc.get('id')}"
    assert doc.get("schemaVersion") == 39, f"{fname}: expected schemaVersion 39, got {doc.get('schemaVersion')}"
    assert doc.get("refresh") == "15s", f"{fname}: expected refresh '15s', got {doc.get('refresh')!r}"

    # Verify unique panel IDs across top-level panels (including rows) and nested row panels.
    seen_panel_ids = set()
    top_panels = doc.get("panels", [])
    assert top_panels, f"{fname}: dashboard must contain panels"
    check_grid_scope(top_panels, f"{fname}:top")
    for p in top_panels:
        pid = p.get("id")
        assert isinstance(pid, int) and not isinstance(pid, bool), f"{fname}/{p.get('title')}: non-int panel id {pid!r}"
        assert pid not in seen_panel_ids, f"{fname}: duplicate panel id {pid}"
        seen_panel_ids.add(pid)
        if p.get("type") == "row":
            nested = p.get("panels", [])
            if nested:
                check_grid_scope(nested, f"{fname}:row({p.get('title')})")
            for child in nested:
                cid = child.get("id")
                assert isinstance(cid, int) and not isinstance(cid, bool), (
                    f"{fname}/{child.get('title')}: non-int nested panel id {cid!r}"
                )
                assert cid not in seen_panel_ids, f"{fname}: duplicate panel id {cid}"
                seen_panel_ids.add(cid)

    # Verify every template variable binds to uid: prometheus and has a non-empty query.
    for var in doc.get("templating", {}).get("list", []):
        assert var.get("datasource", {}).get("uid") == "prometheus", (
            f"{fname}: var {var.get('name')} must bind to datasource uid 'prometheus'"
        )
        assert get_var_query(var).strip(), f"{fname}: var {var.get('name')} has empty query"

    # Verify every leaf panel and target binds to uid: prometheus and has a non-empty expr.
    leaf_panels = list(iter_leaf_panels(doc))
    assert leaf_panels, f"{fname}: must contain at least one leaf panel"
    for p in leaf_panels:
        title = p.get("title")
        assert p.get("datasource", {}).get("uid") == "prometheus", f"{fname}/{title}: panel datasource"
        targets = p.get("targets", [])
        assert targets, f"{fname}/{title}: panel has no targets"
        for t in targets:
            assert t.get("datasource", {}).get("uid") == "prometheus", (
                f"{fname}/{title}/{t.get('refId')}: target datasource"
            )
            expr = t.get("expr")
            assert isinstance(expr, str) and expr.strip(), f"{fname}/{title}/{t.get('refId')}: empty expr"

forger = dashboards["forger-live-observability.json"]
devices = dashboards["devices-observability.json"]
instances = dashboards["instances-observability.json"]
rdma = dashboards["rdma-observability.json"]
kv_cache = dashboards["kv-cache-observability.json"]
model_deployment = dashboards["model-deployment-observability.json"]
model_deployment_pd = dashboards["model-deployment-pd-observability.json"]
model_delivery = dashboards["model-manager-observability.json"]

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
assert rdma.get("title") == "GPUStack RDMA Networking", f"rdma: unexpected title {rdma.get('title')}"

# 1a. Forger dashboard invariants: preserve all 18 gated_titles and 11 instant_titles, keep
#     gpustack_forger_role_info gating on all per-target panels including all live gauges from
#     model_deployment_forger_collector.go, and verify the collapsed Controller Totals (Cluster-Wide)
#     row covers all 13 metrics from model_deployment_forger_metrics.go with sum aggregations.
with open(forger_collector_path, "r", encoding="utf-8") as f:
    forger_live_metrics = {
        "gpustack_forger_" + m.group(1)
        for m in re.finditer(r'forgerMetricPrefix\s*\+\s*"([^"]+)"', f.read())
    }
expected_new_forger_live_gauges = {
    "gpustack_forger_cold_start",
    "gpustack_forger_sandbox_runner_phase",
    "gpustack_forger_sandbox_max_generations",
    "gpustack_forger_token_budget",
    "gpustack_forger_live_cost_microusd",
    "gpustack_forger_wall_time_budget_seconds",
    "gpustack_forger_kernel_share_ratio",
    "gpustack_forger_slo_deficit_windows",
    "gpustack_forger_amdahl_optimizable_share_ratio",
}
assert expected_new_forger_live_gauges.issubset(forger_live_metrics), (
    f"missing expected live gauges in {forger_collector_path}: {expected_new_forger_live_gauges - forger_live_metrics}"
)

with open(forger_metrics_path, "r", encoding="utf-8") as f:
    forger_ctrl_metrics = {
        m.group(1) for m in re.finditer(r'Name:\s*"(gpustack_forger_[^"]+)"', f.read())
    }
assert len(forger_ctrl_metrics) == 13, (
    f"expected 13 Forger controller metrics in {forger_metrics_path}, got {len(forger_ctrl_metrics)}"
)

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

forger_per_target_panels = []
forger_ctrl_rows = []
for p in forger.get("panels", []):
    if p.get("type") == "row":
        if p.get("title") == "Controller Totals (Cluster-Wide)":
            forger_ctrl_rows.append(p)
        else:
            forger_per_target_panels.extend(p.get("panels", []))
    else:
        forger_per_target_panels.append(p)

assert len(forger_ctrl_rows) == 1, "forger dashboard must contain a 'Controller Totals (Cluster-Wide)' row"
ctrl_row = forger_ctrl_rows[0]
assert ctrl_row.get("collapsed") is True and ctrl_row.get("panels"), (
    "forger 'Controller Totals (Cluster-Wide)' row must be collapsed and contain nested panels"
)

seen_forger_titles = set()
per_target_exprs = []
for p in forger_per_target_panels:
    title = p.get("title")
    seen_forger_titles.add(title)
    for t in p.get("targets", []):
        expr = t.get("expr", "")
        per_target_exprs.append(expr)
        assert "gpustack_forger_role_info" in expr, (
            f"forger/{title}/{t.get('refId')} must gate on live gpustack_forger_role_info"
        )
        if title in instant_titles:
            assert t.get("instant") is True, f"forger/{title}/{t.get('refId')} must use instant query"

assert gated_titles.issubset(seen_forger_titles), (
    f"forger missing expected per-target panels: {gated_titles - seen_forger_titles}"
)
per_target_blob = "\n".join(per_target_exprs)
missing_live = {m for m in forger_live_metrics if not re.search(rf'\b{re.escape(m)}\b', per_target_blob)}
assert not missing_live, f"forger per-target panels missing live gauges from collector: {sorted(missing_live)}"

ctrl_exprs = []
for p in ctrl_row.get("panels", []):
    title = p.get("title")
    for t in p.get("targets", []):
        expr = t.get("expr", "")
        ctrl_exprs.append(expr)
        assert re.search(r'\bsum(?:\s+by\s*\(|\s*\()', expr), (
            f"forger Controller Totals/{title}/{t.get('refId')} must aggregate with sum(): {expr}"
        )
ctrl_blob = "\n".join(ctrl_exprs)
missing_ctrl = {
    m for m in forger_ctrl_metrics if not re.search(rf'\b{re.escape(m)}(?:_bucket|_sum|_count)?\b', ctrl_blob)
}
assert not missing_ctrl, f"forger Controller Totals row missing controller metrics: {sorted(missing_ctrl)}"

# Guard against PromQL precedence bug where `/` binds tighter than `or` on micro-USD live cost.
live_cost_targets = [
    t.get("expr", "")
    for p in iter_leaf_panels(forger)
    for t in p.get("targets", [])
    if "gpustack_forger_live_cost_microusd" in t.get("expr", "")
]
assert live_cost_targets, "forger dashboard must query gpustack_forger_live_cost_microusd"
for expr in live_cost_targets:
    if "/ 1e6" in expr and " or " in expr:
        assert expr.strip().startswith("((") and expr.strip().endswith(") / 1e6"), (
            f"forger live_cost_microusd expression must wrap `or` branches in outer parens before `/ 1e6`: {expr}"
        )

for var in forger.get("templating", {}).get("list", []):
    q = get_var_query(var)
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
    collapsed_rows = [
        p for p in doc.get("panels", [])
        if p.get("type") == "row" and p.get("collapsed") is True and p.get("panels")
    ]
    assert collapsed_rows, f"{label} dashboard must include a collapsed Diagnostics row with nested panels"

    var_names = set()
    for var in doc.get("templating", {}).get("list", []):
        var_names.add(var.get("name"))
        qstr = get_var_query(var)
        for metric in metric_re.findall(qstr):
            assert metric in exported_metrics, f"{label} var {var.get('name')} references unknown metric {metric}"
    assert required_vars.issubset(var_names), f"{label} missing template vars: {required_vars - var_names}"

    referenced = set()
    for p in iter_leaf_panels(doc):
        title = p.get("title")
        for t in p.get("targets", []):
            expr = t.get("expr", "")
            for metric in metric_re.findall(expr):
                assert metric in exported_metrics, f"{label}/{title} references unknown metric {metric}"
                referenced.add(metric)
            for sel in collector_selector_re.findall(expr):
                for bad in forbidden_collector_labels:
                    assert not re.search(rf'\b{bad}\s*=~?', sel), (
                        f"{label}/{title} filters collector metric by unsupported label '{bad}': {expr}"
                    )

    assert referenced, f"{label} dashboard must reference gpustack_* metrics"
    if label == "devices":
        for required_partition_metric in (
            "gpustack_accelerator_partition_temperature_celsius",
            "gpustack_accelerator_partition_power_usage_watts",
        ):
            assert required_partition_metric in referenced, (
                f"devices dashboard must reference {required_partition_metric}"
            )
    if label == "rdma":
        assert referenced == expected_rdma_metrics, (
            f"rdma dashboard must cover all 15 RDMA metric families; missing={expected_rdma_metrics - referenced}, extra={referenced - expected_rdma_metrics}"
        )

# 1c. GPU Instances dashboard invariants.
inst_vars = {v.get("name") for v in instances.get("templating", {}).get("list", [])}
assert "target_id" in inst_vars, f"instances missing target_id var: {inst_vars}"
inst_repeat_rows = [
    p for p in instances.get("panels", [])
    if p.get("type") == "row" and p.get("repeat") == "target_id" and p.get("collapsed") is False
]
assert inst_repeat_rows, "instances dashboard must include an expanded repeating target_id row"
for var in instances.get("templating", {}).get("list", []):
    name = var.get("name")
    qstr = get_var_query(var)
    assert "gpustack_instance_accelerator_unhealthy" in qstr, (
        f"instances var {name} must query accelerator-backed series: {qstr}"
    )
    if name in ("instance_name", "target_id"):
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

# 1d. RDMA dashboard invariants (untouched).
for var in rdma.get("templating", {}).get("list", []):
    qstr = get_var_query(var)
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

# 1e. Model Delivery (model-manager-observability.json) invariants.
with open(model_manager_metrics_path, "r", encoding="utf-8") as f:
    mm_exported = {
        m.group(1) for m in re.finditer(r'Name:\s*"(gpustack_model_manager_[^"]+)"', f.read())
    }
assert len(mm_exported) == 7, (
    f"expected 7 gpustack_model_manager_* metrics in {model_manager_metrics_path}, got {len(mm_exported)}"
)

mm_vars = {v.get("name") for v in model_delivery.get("templating", {}).get("list", [])}
assert "node" in mm_vars, f"model-delivery missing required template var 'node': {mm_vars}"
mm_diag_rows = [
    p for p in model_delivery.get("panels", [])
    if p.get("type") == "row" and p.get("title") == "Diagnostics" and p.get("collapsed") is True and p.get("panels")
]
assert mm_diag_rows, "model-delivery dashboard must include a collapsed Diagnostics row with nested panels"

forbidden_tenant_labels = ("namespace", "pod", "artifact", "model_deployment")
forbidden_tenant_group = "|".join(forbidden_tenant_labels)
forbidden_tenant_re = re.compile(
    rf'(?:\b(?:{forbidden_tenant_group})\s*!?=~?|\$\{{(?:{forbidden_tenant_group})(?::[^}}]+)?\}}'
    rf'|\$(?:{forbidden_tenant_group})\b|\b(?:by|without)\s*\([^)]*\b(?:{forbidden_tenant_group})\b)'
)
mm_exprs = []
for var in model_delivery.get("templating", {}).get("list", []):
    qstr = get_var_query(var)
    assert not forbidden_tenant_re.search(qstr), (
        f"model-delivery var {var.get('name')} must not reference tenant labels: {qstr}"
    )
    for m in re.findall(r'\bgpustack_model_manager_[a-z0-9_]+\b', qstr):
        base = re.sub(r'_(?:bucket|sum|count)$', '', m)
        assert m in mm_exported or base in mm_exported, f"model-delivery var references unknown metric {m}"

for p in iter_leaf_panels(model_delivery):
    title = p.get("title")
    for t in p.get("targets", []):
        expr = t.get("expr", "")
        mm_exprs.append(expr)
        assert not forbidden_tenant_re.search(expr), (
            f"model-delivery/{title}/{t.get('refId')} must not filter by tenant labels: {expr}"
        )
        for m in re.findall(r'\bgpustack_model_manager_[a-z0-9_]+\b', expr):
            base = re.sub(r'_(?:bucket|sum|count)$', '', m)
            assert m in mm_exported or base in mm_exported, (
                f"model-delivery/{title} references unknown metric {m}"
            )

mm_blob = "\n".join(mm_exprs)
missing_mm = {
    m for m in mm_exported if not re.search(rf'\b{re.escape(m)}(?:_bucket|_sum|_count)?\b', mm_blob)
}
assert not missing_mm, f"model-delivery dashboard missing metrics from metrics.go: {sorted(missing_mm)}"

# 1f. KV Cache (kv-cache-observability.json) invariants.
with open(mooncake_admin_path, "r", encoding="utf-8") as f:
    mc_master_metrics = {
        m.group(1) for m in re.finditer(r'metric[A-Za-z0-9_]+\s*=\s*"(master_[^"]+)"', f.read())
    }
assert len(mc_master_metrics) == 7, (
    f"expected 7 Mooncake master metrics in {mooncake_admin_path}, got {len(mc_master_metrics)}"
)

with open(mooncake_tenant_path, "r", encoding="utf-8") as f:
    mc_tenant_metrics = {
        m.group(1) for m in re.finditer(r'metric[A-Za-z0-9_]+\s*=\s*"(mooncake_tenant_quota_[^"]+)"', f.read())
    }
assert len(mc_tenant_metrics) == 13, (
    f"expected 13 Mooncake tenant metrics (0.3.12.post1 + 0.3.13 + shared/global) in {mooncake_tenant_path}, "
    f"got {len(mc_tenant_metrics)}"
)

kv_vars = {v.get("name") for v in kv_cache.get("templating", {}).get("list", [])}
expected_kv_vars = {"kv_cache_backend", "tenant_id", "namespace", "model_deployment", "target_id"}
assert expected_kv_vars.issubset(kv_vars), f"kv-cache missing template vars: {expected_kv_vars - kv_vars}"
kv_repeat_rows = [
    p for p in kv_cache.get("panels", [])
    if p.get("type") == "row" and p.get("repeat") == "target_id" and p.get("collapsed") is False
]
assert kv_repeat_rows, "kv-cache dashboard must include an expanded repeating target_id row for workload panels"
for var in kv_cache.get("templating", {}).get("list", []):
    vname = var.get("name")
    qstr = get_var_query(var)
    if "master_" in qstr or "mooncake_tenant_quota_" in qstr:
        assert "$namespace" not in qstr and "$model_deployment" not in qstr, (
            f"kv-cache var {vname} master/tenant query must not reference workload vars: {qstr}"
        )
    if "vllm:" in qstr or "sglang:" in qstr:
        assert "$kv_cache_backend" not in qstr and "$tenant_id" not in qstr, (
            f"kv-cache var {vname} engine query must not reference backend/tenant vars: {qstr}"
        )

kv_diag_rows = [
    p for p in kv_cache.get("panels", [])
    if p.get("type") == "row" and p.get("title") == "Diagnostics" and p.get("collapsed") is True and p.get("panels")
]
assert kv_diag_rows, "kv-cache dashboard must include a collapsed Diagnostics row with nested panels"

kv_exprs = []
for p in iter_leaf_panels(kv_cache):
    title = p.get("title")
    for t in p.get("targets", []):
        expr = t.get("expr", "")
        kv_exprs.append(expr)
        assert "vector(0)" not in expr, f"kv-cache/{title}/{t.get('refId')} must not use vector(0): {expr}"
        is_mc = bool(re.search(r'\b(?:master_|mooncake_tenant_quota_)', expr))
        is_engine = ("vllm:" in expr) or ("sglang:" in expr)
        assert not (is_mc and is_engine), f"kv-cache/{title}: query mixes master/tenant and engine series: {expr}"
        if is_mc:
            assert "$namespace" not in expr and "$model_deployment" not in expr, (
                f"kv-cache/{title}: master/tenant query must not reference $namespace/$model_deployment: {expr}"
            )
        if is_engine:
            assert "$kv_cache_backend" not in expr and "$tenant_id" not in expr, (
                f"kv-cache/{title}: engine query must not reference $kv_cache_backend/$tenant_id: {expr}"
            )
            assert_engine_rank0_selectors("kv-cache", title, expr)
            assert_vllm_external_prefix_excludes_decode("kv-cache", title, expr)

kv_blob = "\n".join(kv_exprs)
missing_mc_master = {m for m in mc_master_metrics if not re.search(rf'\b{re.escape(m)}\b', kv_blob)}
assert not missing_mc_master, f"kv-cache dashboard missing Mooncake master metrics: {sorted(missing_mc_master)}"
missing_mc_tenant = {m for m in mc_tenant_metrics if not re.search(rf'\b{re.escape(m)}\b', kv_blob)}
assert not missing_mc_tenant, f"kv-cache dashboard missing Mooncake tenant metrics: {sorted(missing_mc_tenant)}"

# 1g. Model Deployment & Model Deployment P/D + Routing invariants.
expected_infra_routes = {
    "/healthz",
    "/readyz",
    "/health",
    "/liveness",
    "/readiness",
    "/health_generate",
    "/metrics",
    "/observer/endpoints",
}
router_metric_re = re.compile(r'\b(?:llm_d_epp_|vllm_router_|sgl_router_|smg_)')

for label, doc, req_vars in [
    ("model-deployment", model_deployment, {"namespace", "model_deployment", "target_id", "role", "role_kind", "pod"}),
    ("model-deployment-pd", model_deployment_pd, {"namespace", "model_deployment", "target_id", "role_kind", "router", "pod"}),
]:
    vnames = {v.get("name") for v in doc.get("templating", {}).get("list", [])}
    assert req_vars.issubset(vnames), f"{label} missing template vars: {req_vars - vnames}"

    repeat_rows = [
        p for p in doc.get("panels", [])
        if p.get("type") == "row" and p.get("repeat") == "target_id" and p.get("collapsed") is False
    ]
    assert repeat_rows, f"{label} dashboard must include an expanded repeating target_id row"

    diag_rows = [
        p for p in doc.get("panels", [])
        if p.get("type") == "row" and p.get("title") == "Diagnostics" and p.get("collapsed") is True and p.get("panels")
    ]
    assert diag_rows, f"{label} dashboard must include a collapsed Diagnostics row with nested panels"

    for var in doc.get("templating", {}).get("list", []):
        vname = var.get("name")
        qstr = get_var_query(var)
        if vname in ("role", "role_kind"):
            assert "$router" not in qstr, f"{label} var {vname} must not filter by $router: {qstr}"
        if vname == "router":
            assert "$role_kind" not in qstr and "$role" not in qstr, (
                f"{label} var {vname} must not filter by $role/$role_kind: {qstr}"
            )

    saw_kv_panel = False
    saw_sgl_router_req_resp = False
    for p in iter_leaf_panels(doc):
        title = p.get("title")
        panel_exprs = [t.get("expr", "") for t in p.get("targets", [])]
        joined = "\n".join(panel_exprs)

        if "vllm:kv_cache_usage_perc" in joined or "sglang:token_usage" in joined:
            saw_kv_panel = True
            if p.get("type") == "table":
                has_percentunit_override = any(
                    prop.get("id") == "unit" and prop.get("value") == "percentunit"
                    for ov in p.get("fieldConfig", {}).get("overrides", [])
                    for prop in ov.get("properties", [])
                )
                assert has_percentunit_override, (
                    f"{label}/{title}: table panel displaying KV cache usage must set percentunit column override"
                )
            else:
                unit = p.get("fieldConfig", {}).get("defaults", {}).get("unit")
                assert unit == "percentunit", (
                    f"{label}/{title}: KV cache usage panel must use unit 'percentunit', got {unit!r}"
                )

        for t in p.get("targets", []):
            expr = t.get("expr", "")
            unquoted = strip_quoted(expr)
            has_vllm = "vllm:" in expr
            has_sglang = "sglang:" in expr
            is_engine = has_vllm or has_sglang or ('role!=""' in expr)
            is_router = bool(router_metric_re.search(expr)) or ('router!=""' in expr)

            assert not (is_engine and is_router), (
                f"{label}/{title}/{t.get('refId')}: query mixes engine and router series: {expr}"
            )
            if is_engine:
                assert "$router" not in expr, (
                    f"{label}/{title}/{t.get('refId')}: engine query must not filter by $router: {expr}"
                )
            if is_router:
                assert "$role_kind" not in expr and "$role" not in expr, (
                    f"{label}/{title}/{t.get('refId')}: router query must not filter by $role/$role_kind: {expr}"
                )
            if has_vllm or has_sglang:
                assert_engine_rank0_selectors(label, title, expr)
            if has_vllm and has_sglang:
                assert "+" not in unquoted, (
                    f"{label}/{title}/{t.get('refId')}: must not use binary '+' across vLLM and SGLang series: {expr}"
                )
                if "histogram_quantile(" in expr:
                    assert not re.search(r'sum\s+by\s*\(\s*le\s*\)', expr), (
                        f"{label}/{title}/{t.get('refId')}: mixed-engine histogram_quantile must preserve __name__ (not bare `sum by (le)`): {expr}"
                    )
            if "request_time_per_output_token_seconds_bucket" in expr:
                assert 'role_kind!="prefill"' in expr, (
                    f"{label}/{title}/{t.get('refId')}: vLLM TPOT must exclude role_kind!=\"prefill\": {expr}"
                )
            assert_vllm_external_prefix_excludes_decode(label, title, expr)

            if "sgl_router_requests_total" in expr or "sgl_router_responses_total" in expr:
                saw_sgl_router_req_resp = True
                sgl_sels = []
                for m in re.finditer(r'sgl_router_(?:requests|responses)_total\s*\{([^}]*)\}', expr):
                    sgl_sels.append(m.group(1))
                for m in re.finditer(
                    r'\{([^{}]*__name__\s*=~?\s*"[^"]*sgl_router_(?:requests|responses)_total[^"]*"[^{}]*)\}',
                    expr,
                ):
                    sgl_sels.append(m.group(1))
                assert sgl_sels, f"{label}/{title}: missing selector on sgl_router request/response query: {expr}"
                for sel in sgl_sels:
                    rm = re.search(r'route!~"([^"]+)"', sel)
                    assert rm, f"{label}/{title}: sgl_router query must exclude infra routes via route!~: {expr}"
                    excluded = set(rm.group(1).split("|"))
                    assert expected_infra_routes.issubset(excluded), (
                        f"{label}/{title}: sgl_router route!~ missing infra routes: {expected_infra_routes - excluded}"
                    )

    if label == "model-deployment":
        assert saw_kv_panel, "model-deployment dashboard must include KV cache usage panels"
    if label == "model-deployment-pd":
        assert saw_sgl_router_req_resp, "model-deployment-pd dashboard must include sgl_router request/response queries"
PY

# 2. Default render must emit ZERO Prometheus or Grafana workloads/resources and NO Prometheus rule
#    in device-manager or model-manager NetworkPolicies.
disabled="$(render)"
if grep -Fq 'Source: gpustack-operator/templates/monitoring/' <<<"${disabled}"; then
  echo "default render unexpectedly emitted standalone monitoring resources" >&2
  exit 1
fi
if ! grep -Fq 'Source: gpustack-operator/templates/metrics-reader-rbac.yaml' <<<"${disabled}"; then
  echo "default render missing unconditional metrics-reader ClusterRole" >&2
  exit 1
fi

disabled_np="$(render --set deviceManager.networkPolicy.enabled=true --set modelManager.networkPolicy.enabled=true)"
if grep -Fq 'app.kubernetes.io/component: prometheus' <<<"${disabled_np}"; then
  echo "default render with NetworkPolicies enabled unexpectedly admitted prometheus" >&2
  exit 1
fi

disabled_mm_port0_np="$(render --set modelManager.networkPolicy.enabled=true --set modelManager.port=0)"
if grep -Fq 'app.kubernetes.io/component: prometheus' <<<"${disabled_mm_port0_np}"; then
  echo "default render with modelManager.port=0 unexpectedly admitted prometheus" >&2
  exit 1
fi
if ! grep -Fq 'Source: gpustack-operator/templates/model-manager/networkpolicy.yaml' <<<"${disabled_mm_port0_np}"; then
  echo "default render with modelManager.networkPolicy.enabled=true and port=0 unexpectedly omitted NetworkPolicy" >&2
  exit 1
fi

# 3. Opt-in render (default scrapeWorkloads=true) plus scrapeWorkloads=false, deviceManager=false,
#    modelManager=false, and hardened TLS matrix — parsed structurally with yaml.safe_load.
enabled_file="${tmp_dir}/enabled.yaml"
no_workloads_file="${tmp_dir}/no-workloads.yaml"
no_dm_file="${tmp_dir}/no-dm.yaml"
no_mm_file="${tmp_dir}/no-mm.yaml"
hardened_file="${tmp_dir}/hardened.yaml"

render --set observability.standaloneMonitoring.enabled=true >"${enabled_file}"
render \
  --set observability.standaloneMonitoring.enabled=true \
  --set observability.standaloneMonitoring.prometheus.scrapeWorkloads=false >"${no_workloads_file}"
render \
  --set observability.standaloneMonitoring.enabled=true \
  --set deviceManager.enabled=false >"${no_dm_file}"
render \
  --set observability.standaloneMonitoring.enabled=true \
  --set modelManager.enabled=false \
  --set modelManager.networkPolicy.enabled=true >"${no_mm_file}"
render \
  --set observability.standaloneMonitoring.enabled=true \
  --set observability.standaloneMonitoring.prometheus.insecureSkipVerify=false \
  --set observability.standaloneMonitoring.prometheus.caConfigMapName=worker-ca \
  --set observability.standaloneMonitoring.prometheus.retention=7d \
  --set observability.standaloneMonitoring.grafana.anonymousAuth=false >"${hardened_file}"

for needle in \
  'Source: gpustack-operator/templates/monitoring/prometheus-deployment.yaml' \
  'Source: gpustack-operator/templates/monitoring/grafana-deployment.yaml' \
  'image: prom/prometheus:v3.5.1' \
  'image: grafana/grafana:12.2.4' \
  'uid: prometheus' \
  'path: /etc/dashboards' \
  'foldersFromFilesStructure: true'; do
  if ! grep -Fq "${needle}" "${enabled_file}"; then
    echo "opt-in render missing expected fragment: ${needle}" >&2
    exit 1
  fi
done

for needle in \
  'ca_file: /etc/prometheus/ca/ca.crt' \
  'insecure_skip_verify: false' \
  '--storage.tsdb.retention.time=7d' \
  'value: "false"'; do
  if ! grep -Fq -- "${needle}" "${hardened_file}"; then
    echo "hardened opt-in render missing expected fragment: ${needle}" >&2
    exit 1
  fi
done
if grep -Fq 'GF_AUTH_ANONYMOUS_ORG_ROLE' "${hardened_file}"; then
  echo "anonymousAuth=false unexpectedly rendered GF_AUTH_ANONYMOUS_ORG_ROLE" >&2
  exit 1
fi

python3 - \
  "${enabled_file}" \
  "${no_workloads_file}" \
  "${no_dm_file}" \
  "${no_mm_file}" \
  "${hardened_file}" <<'PY'
import json, re, sys, yaml

enabled_path, no_workloads_path, no_dm_path, no_mm_path, hardened_path = sys.argv[1:6]


def parse_manifest(path):
    with open(path, "r", encoding="utf-8") as f:
        raw = f.read()
    entries = []
    for chunk in re.split(r'(?m)^---\s*$', raw):
        chunk = chunk.strip()
        if not chunk:
            continue
        m = re.search(r'(?m)^#\s*Source:\s*(\S+)\s*$', chunk)
        source = m.group(1) if m else ""
        doc = yaml.safe_load(chunk)
        if doc is None:
            continue
        entries.append((source, doc, chunk))
    return entries


def find_docs(entries, source_suffix, kind=None):
    out = []
    for source, doc, chunk in entries:
        if source.endswith(source_suffix) and (kind is None or doc.get("kind") == kind):
            out.append((doc, chunk))
    return out


def load_prom_jobs(entries):
    cms = find_docs(entries, "templates/monitoring/prometheus-configmap.yaml", kind="ConfigMap")
    assert len(cms) == 1, f"expected 1 prometheus ConfigMap, got {len(cms)}"
    cm, _ = cms[0]
    prom_cfg = yaml.safe_load(cm["data"]["prometheus.yml"])
    assert isinstance(prom_cfg, dict) and isinstance(prom_cfg.get("scrape_configs"), list)
    jobs = {}
    for job in prom_cfg["scrape_configs"]:
        name = job["job_name"]
        assert name not in jobs, f"duplicate prometheus job_name: {name}"
        assert job.get("honor_labels") is False, f"job {name} must set honor_labels: false"
        jobs[name] = job
    return jobs


def get_prom_checksum(entries):
    deps = find_docs(entries, "templates/monitoring/prometheus-deployment.yaml", kind="Deployment")
    assert len(deps) == 1, f"expected 1 prometheus Deployment, got {len(deps)}"
    dep, _ = deps[0]
    ann = dep["spec"]["template"]["metadata"].get("annotations", {})
    checksum = ann.get("checksum/config")
    assert isinstance(checksum, str) and re.fullmatch(r'[0-9a-f]{64}', checksum), (
        f"prometheus Deployment missing valid sha256 checksum/config annotation, got {checksum!r}"
    )
    return checksum


def get_prom_cluster_role_rules(entries):
    crs = find_docs(entries, "templates/monitoring/prometheus-rbac.yaml", kind="ClusterRole")
    assert len(crs) == 1, f"expected 1 prometheus ClusterRole, got {len(crs)}"
    return crs[0][0].get("rules", [])


# 3a. Default opt-in render: all 5 scrape jobs, RBAC, checksum, 7 Grafana ConfigMaps & mounts.
enabled = parse_manifest(enabled_path)
jobs = load_prom_jobs(enabled)
expected_all_jobs = {
    "gpustack-operator-worker",
    "gpustack-operator-device-manager",
    "gpustack-operator-model-manager",
    "gpustack-operator-kv-cache-backend",
    "gpustack-operator-model-deployment",
}
assert set(jobs.keys()) == expected_all_jobs, f"expected 5 scrape jobs, got {sorted(jobs.keys())}"

# Worker job
w = jobs["gpustack-operator-worker"]
assert w.get("scheme") == "https" and w.get("metrics_path") == "/metrics"
assert w.get("authorization", {}).get("type") == "Bearer"
assert w.get("tls_config", {}).get("insecure_skip_verify") is True
assert "ca_file" not in w.get("tls_config", {})
assert w["kubernetes_sd_configs"][0]["role"] == "endpoints"

# Device-manager job
dm = jobs["gpustack-operator-device-manager"]
assert dm.get("scheme") == "https" and dm.get("metrics_path") == "/metrics"
assert dm.get("tls_config") == {"insecure_skip_verify": True}
assert dm.get("authorization") == {
    "type": "Bearer",
    "credentials_file": "/var/run/secrets/kubernetes.io/serviceaccount/token",
}
assert dm["kubernetes_sd_configs"][0]["role"] == "endpoints"
dm_relabels = dm.get("relabel_configs", [])
assert any(
    r.get("source_labels") == ["__meta_kubernetes_service_name"]
    and r.get("action") == "keep"
    and r.get("regex") == "gpustack-operator-device-manager"
    for r in dm_relabels
), "device-manager job missing service name keep relabel"
assert any(
    r.get("source_labels") == ["__meta_kubernetes_endpoint_port_name"]
    and r.get("action") == "keep"
    and r.get("regex") == "https"
    for r in dm_relabels
), "device-manager job missing https port keep relabel"
assert "gpustack.ai/manufacturer" not in yaml.safe_dump(dm)

# Model-manager job
mm = jobs["gpustack-operator-model-manager"]
assert mm.get("scheme") == "https" and mm.get("metrics_path") == "/metrics"
assert mm.get("tls_config") == {"insecure_skip_verify": True}
assert mm.get("authorization") == {
    "type": "Bearer",
    "credentials_file": "/var/run/secrets/kubernetes.io/serviceaccount/token",
}
assert mm["kubernetes_sd_configs"][0]["role"] == "endpoints"
mm_relabels = mm.get("relabel_configs", [])
assert any(
    r.get("source_labels") == ["__meta_kubernetes_service_name"]
    and r.get("action") == "keep"
    and r.get("regex") == "gpustack-operator-model-manager"
    for r in mm_relabels
), "model-manager job missing service name keep relabel"
assert any(
    r.get("source_labels") == ["__meta_kubernetes_endpoint_port_name"]
    and r.get("action") == "keep"
    and r.get("regex") == "https"
    for r in mm_relabels
), "model-manager job missing https port keep relabel"
assert any(
    r.get("source_labels") == ["__meta_kubernetes_endpoint_node_name"]
    and r.get("action") == "replace"
    and r.get("target_label") == "node"
    for r in mm_relabels
), "model-manager job must relabel __meta_kubernetes_endpoint_node_name to node"

# KV-cache-backend job
kv = jobs["gpustack-operator-kv-cache-backend"]
assert kv.get("scheme") == "http" and kv.get("metrics_path") == "/metrics"
assert "tls_config" not in kv and "authorization" not in kv
assert kv["kubernetes_sd_configs"][0]["role"] == "endpoints"
kv_relabels = kv.get("relabel_configs", [])
for src_lbl, action, regex, target in [
    ("__meta_kubernetes_service_label_app_kubernetes_io_name", "keep", "kv-cache-backend", None),
    ("__meta_kubernetes_service_label_app_kubernetes_io_component", "keep", "leader", None),
    ("__meta_kubernetes_endpoint_port_name", "keep", "admin", None),
    ("__meta_kubernetes_service_label_app_kubernetes_io_instance", "replace", None, "kv_cache_backend"),
]:
    assert any(
        r.get("source_labels") == [src_lbl]
        and r.get("action") == action
        and (regex is None or r.get("regex") == regex)
        and (target is None or r.get("target_label") == target)
        for r in kv_relabels
    ), f"kv-cache-backend job missing relabel for {src_lbl}"

# Model-deployment workload job
md = jobs["gpustack-operator-model-deployment"]
assert md.get("tls_config") == {"insecure_skip_verify": True}
assert "authorization" not in md
assert "scrape_timeout" not in md, (
    "model-deployment job must omit hardcoded scrape_timeout so short scrapeInterval values work"
)
assert isinstance(md.get("sample_limit"), int) and md["sample_limit"] > 0, (
    f"model-deployment job must set positive sample_limit, got {md.get('sample_limit')!r}"
)
assert md.get("body_size_limit"), "model-deployment job must set body_size_limit"
assert md["kubernetes_sd_configs"] == [{"role": "pod"}], (
    f"model-deployment job must use cluster-wide role: pod, got {md['kubernetes_sd_configs']}"
)
md_relabels = md.get("relabel_configs", [])
md_metric_relabels = md.get("metric_relabel_configs", [])
name_keeps = [
    r for r in md_metric_relabels
    if r.get("source_labels") == ["__name__"] and r.get("action") == "keep"
]
assert name_keeps, "model-deployment job must allowlist workload metric names via metric_relabel_configs"
name_re = re.compile(name_keeps[0]["regex"])
for allowed_metric in (
    "vllm:num_requests_running",
    "sglang:num_running_reqs",
    "llm_d_epp_request_total",
    "vllm_router_requests_total",
    "sgl_router_requests_total",
    "smg_router_requests_total",
):
    assert name_re.fullmatch(allowed_metric), f"metric_relabel allowlist must permit {allowed_metric}"
for spoofed_metric in (
    "gpustack_rdma_port_state",
    "gpustack_forger_role_info",
    "gpustack_model_manager_stored_bytes",
    "master_total_capacity_bytes",
    "mooncake_tenant_quota_over_quota",
):
    assert not name_re.fullmatch(spoofed_metric), (
        f"metric_relabel allowlist must block tenant-spoofed {spoofed_metric}"
    )

assert any(
    r.get("source_labels") == ["__meta_kubernetes_pod_container_init"]
    and r.get("action") == "drop"
    and str(r.get("regex")) == "true"
    for r in md_relabels
), "model-deployment job must drop initContainers"

assert any(
    r.get("source_labels") == ["__meta_kubernetes_pod_label_app_kubernetes_io_name"]
    and r.get("action") == "keep"
    and r.get("regex") == "model-deployment"
    for r in md_relabels
), "model-deployment job must scope to app.kubernetes.io/name=model-deployment"

assert any(
    r.get("source_labels") == ["__meta_kubernetes_pod_annotation_prometheus_io_scrape"]
    and r.get("action") == "keep"
    and str(r.get("regex")) == "true"
    for r in md_relabels
), "model-deployment job must require prometheus.io/scrape=true"

port_keeps = [
    r for r in md_relabels
    if r.get("source_labels") == ["__meta_kubernetes_pod_annotation_prometheus_io_port"]
    and r.get("action") == "keep"
]
assert port_keeps and re.compile(port_keeps[0]["regex"]).fullmatch("8000") and not re.compile(port_keeps[0]["regex"]).fullmatch("8000/bad"), (
    f"model-deployment job must validate numeric prometheus.io/port, got {port_keeps}"
)

scheme_keeps = [
    r for r in md_relabels
    if r.get("source_labels") == ["__meta_kubernetes_pod_annotation_prometheus_io_scheme"]
    and r.get("action") == "keep"
]
assert scheme_keeps, "model-deployment job must restrict prometheus.io/scheme"
scheme_re = re.compile(scheme_keeps[0]["regex"])
assert scheme_re.fullmatch("http") and scheme_re.fullmatch("https")
assert not scheme_re.fullmatch("") and not scheme_re.fullmatch("ftp") and not scheme_re.fullmatch("file")

phase_drops = [
    r for r in md_relabels
    if r.get("source_labels") == ["__meta_kubernetes_pod_phase"] and r.get("action") == "drop"
]
assert phase_drops, "model-deployment job must drop non-Running Pod phases"
phase_re = re.compile(phase_drops[0]["regex"])
for bad_phase in ("Pending", "Succeeded", "Failed", "Unknown"):
    assert phase_re.fullmatch(bad_phase), f"pod_phase drop regex must match {bad_phase}"
assert not phase_re.fullmatch("Running"), "pod_phase drop regex must not drop Running pods"

path_keeps = [
    r for r in md_relabels
    if r.get("source_labels") == ["__meta_kubernetes_pod_annotation_prometheus_io_path"]
    and r.get("action") == "keep"
]
assert path_keeps, "model-deployment job must restrict prometheus.io/path"
path_re = re.compile(path_keeps[0]["regex"])
assert path_re.fullmatch("/metrics"), (
    f"prometheus.io/path keep regex must allow /metrics, got {path_keeps[0]['regex']}"
)
for bad_path in ("", "/debug/pprof", "/metrics/extra", "/healthz", "/../etc/passwd"):
    assert not path_re.fullmatch(bad_path), f"prometheus.io/path regex must reject {bad_path}"

addr_rewrites = [
    r for r in md_relabels
    if r.get("source_labels") == ["__meta_kubernetes_pod_ip", "__meta_kubernetes_pod_annotation_prometheus_io_port"]
    and r.get("action") == "replace"
    and r.get("target_label") == "__address__"
]
assert len(addr_rewrites) == 2, (
    f"model-deployment job must rewrite __address__ from __meta_kubernetes_pod_ip for IPv4 and IPv6, got {addr_rewrites}"
)
def apply_pod_ip_rewrite(pod_ip, port):
    sample = f"{pod_ip};{port}"
    out = None
    for rule in addr_rewrites:
        m = re.compile(rule["regex"]).fullmatch(sample)
        if m:
            rep = rule["replacement"].replace("$1", m.group(1)).replace("$2", m.group(2))
            out = rep
    return out
assert apply_pod_ip_rewrite("10.0.0.5", "8000") == "10.0.0.5:8000"
assert apply_pod_ip_rewrite("fd00::1", "8000") == "[fd00::1]:8000"
assert apply_pod_ip_rewrite("2001:db8::42", "9090") == "[2001:db8::42]:9090"

target_labels = {r.get("target_label") for r in md_relabels if r.get("target_label")}
for req_lbl in ("namespace", "pod", "node", "model_deployment", "role", "role_kind", "router"):
    assert req_lbl in target_labels, f"model-deployment job missing target_label {req_lbl}"
for forbidden_lbl in ("container", "port", "container_name", "port_name"):
    assert forbidden_lbl not in target_labels, (
        f"model-deployment job must not attach {forbidden_lbl} target_label"
    )

# ClusterRole with scrapeWorkloads=true
enabled_cr_rules = get_prom_cluster_role_rules(enabled)
assert {"nonResourceURLs": ["/metrics"], "verbs": ["get"]} in enabled_cr_rules, (
    f"ClusterRole missing /metrics rule: {enabled_cr_rules}"
)
assert any(
    r.get("apiGroups") == [""]
    and r.get("resources") == ["pods"]
    and set(r.get("verbs", [])) == {"get", "list", "watch"}
    for r in enabled_cr_rules
), f"ClusterRole missing cluster-wide pods read rule when scrapeWorkloads=true: {enabled_cr_rules}"

enabled_checksum = get_prom_checksum(enabled)

# 3b. All 7 per-module Grafana dashboard ConfigMaps (< 512 KiB, disjoint keys) & 7 Deployment mounts.
grafana_cms = find_docs(enabled, "templates/monitoring/grafana-configmap.yaml", kind="ConfigMap")
cm_by_name = {doc["metadata"]["name"]: (doc, chunk) for doc, chunk in grafana_cms}
assert "gpustack-operator-grafana-dashboards" not in cm_by_name, (
    "legacy combined dashboards ConfigMap must not exist"
)

expected_dash_cms = {
    "gpustack-operator-grafana-dashboards-forger": {"forger-live-observability.json"},
    "gpustack-operator-grafana-dashboards-devices": {"devices-observability.json"},
    "gpustack-operator-grafana-dashboards-instances": {"instances-observability.json"},
    "gpustack-operator-grafana-dashboards-rdma": {"rdma-observability.json"},
    "gpustack-operator-grafana-dashboards-kv-cache": {"kv-cache-observability.json"},
    "gpustack-operator-grafana-dashboards-model-deployment": {
        "model-deployment-observability.json",
        "model-deployment-pd-observability.json",
    },
    "gpustack-operator-grafana-dashboards-model-delivery": {"model-manager-observability.json"},
}
expected_all_cm_names = set(expected_dash_cms.keys()) | {"gpustack-operator-grafana-provisioning"}
assert set(cm_by_name.keys()) == expected_all_cm_names, (
    f"Grafana ConfigMap mismatch: missing={expected_all_cm_names - set(cm_by_name.keys())}, "
    f"extra={set(cm_by_name.keys()) - expected_all_cm_names}"
)

seen_keys = set()
for cm_name, expected_keys in expected_dash_cms.items():
    doc, chunk = cm_by_name[cm_name]
    data_keys = set(doc.get("data", {}).keys())
    assert data_keys == expected_keys, f"{cm_name}: expected keys {expected_keys}, got {data_keys}"
    assert seen_keys.isdisjoint(data_keys), f"duplicate dashboard keys across ConfigMaps: {seen_keys & data_keys}"
    seen_keys.update(data_keys)
    for k, val in doc["data"].items():
        parsed = json.loads(val)
        assert parsed.get("uid"), f"{cm_name}/{k} missing uid"
    size_bytes = len(chunk.encode("utf-8"))
    assert size_bytes < 512 * 1024, f"ConfigMap {cm_name} too large ({size_bytes} bytes)"

graf_deps = find_docs(enabled, "templates/monitoring/grafana-deployment.yaml", kind="Deployment")
assert len(graf_deps) == 1, f"expected 1 grafana Deployment, got {len(graf_deps)}"
graf_spec = graf_deps[0][0]["spec"]["template"]["spec"]
mounts = {m["name"]: m for m in graf_spec["containers"][0]["volumeMounts"]}
volumes = {v["name"]: v for v in graf_spec["volumes"]}
for mod in ("forger", "devices", "instances", "rdma", "kv-cache", "model-deployment", "model-delivery"):
    vname = f"dashboards-{mod}"
    assert vname in mounts, f"grafana Deployment missing volumeMount {vname}"
    assert mounts[vname]["mountPath"] == f"/etc/dashboards/{mod}", (
        f"grafana Deployment wrong mountPath for {vname}: {mounts[vname]['mountPath']}"
    )
    assert mounts[vname].get("readOnly") is True, f"grafana Deployment mount {vname} must be readOnly"
    assert vname in volumes, f"grafana Deployment missing volume {vname}"
    assert volumes[vname].get("configMap", {}).get("name") == f"gpustack-operator-grafana-dashboards-{mod}", (
        f"grafana Deployment volume {vname} points to wrong ConfigMap: {volumes[vname]}"
    )

# 3c. scrapeWorkloads=false omits workload job, restricts ClusterRole strictly to /metrics, and changes checksum.
no_workloads = parse_manifest(no_workloads_path)
nw_jobs = load_prom_jobs(no_workloads)
assert "gpustack-operator-model-deployment" not in nw_jobs, (
    "scrapeWorkloads=false unexpectedly emitted gpustack-operator-model-deployment"
)
assert set(nw_jobs.keys()) == expected_all_jobs - {"gpustack-operator-model-deployment"}
nw_cr_rules = get_prom_cluster_role_rules(no_workloads)
assert nw_cr_rules == [{"nonResourceURLs": ["/metrics"], "verbs": ["get"]}], (
    f"scrapeWorkloads=false must restrict ClusterRole strictly to /metrics, got {nw_cr_rules}"
)
nw_checksum = get_prom_checksum(no_workloads)
assert nw_checksum != enabled_checksum, (
    f"prometheus checksum/config did not change when scrapeWorkloads flipped ({enabled_checksum})"
)

# 3d. deviceManager.enabled=false omits device-manager scrape job.
no_dm = parse_manifest(no_dm_path)
no_dm_jobs = load_prom_jobs(no_dm)
assert "gpustack-operator-device-manager" not in no_dm_jobs
assert set(no_dm_jobs.keys()) == expected_all_jobs - {"gpustack-operator-device-manager"}

# 3e. modelManager.enabled=false omits model-manager scrape job, Service, and NetworkPolicy.
no_mm = parse_manifest(no_mm_path)
no_mm_jobs = load_prom_jobs(no_mm)
assert "gpustack-operator-model-manager" not in no_mm_jobs
assert set(no_mm_jobs.keys()) == expected_all_jobs - {"gpustack-operator-model-manager"}
assert not find_docs(no_mm, "templates/model-manager/service.yaml"), (
    "modelManager.enabled=false unexpectedly emitted model-manager Service"
)
assert not find_docs(no_mm, "templates/model-manager/networkpolicy.yaml"), (
    "modelManager.enabled=false unexpectedly emitted model-manager NetworkPolicy"
)

# 3f. Hardened TLS matrix across all 5 jobs.
hardened = parse_manifest(hardened_path)
h_jobs = load_prom_jobs(hardened)
assert set(h_jobs.keys()) == expected_all_jobs

hw = h_jobs["gpustack-operator-worker"]
assert hw["tls_config"].get("ca_file") == "/etc/prometheus/ca/ca.crt"
assert hw["tls_config"].get("insecure_skip_verify") is False
assert hw.get("authorization", {}).get("type") == "Bearer"

for job_name in (
    "gpustack-operator-device-manager",
    "gpustack-operator-model-manager",
):
    j = h_jobs[job_name]
    assert j.get("tls_config", {}).get("insecure_skip_verify") is True, (
        f"hardened {job_name} must keep insecure_skip_verify: true"
    )
    assert "ca_file" not in j.get("tls_config", {}), f"hardened {job_name} must not set ca_file"
    assert j.get("authorization") == {
        "type": "Bearer",
        "credentials_file": "/var/run/secrets/kubernetes.io/serviceaccount/token",
    }, f"hardened {job_name} must set Bearer authorization"

hmd = h_jobs["gpustack-operator-model-deployment"]
assert hmd.get("tls_config", {}).get("insecure_skip_verify") is True
assert "ca_file" not in hmd.get("tls_config", {})
assert "authorization" not in hmd

hkv = h_jobs["gpustack-operator-kv-cache-backend"]
assert hkv.get("scheme") == "http"
assert "tls_config" not in hkv and "authorization" not in hkv
PY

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

# 6. NetworkPolicy admission matrix for worker, device-manager, and model-manager.
if render \
  --set worker.networkPolicy.enabled=true >/dev/null 2>&1; then
  echo "expected render failure when worker.networkPolicy.enabled=true with empty controlPlane and extraIngress" >&2
  exit 1
fi

np_worker_default_file="${tmp_dir}/np-worker-default.yaml"
np_worker_custom_file="${tmp_dir}/np-worker-custom.yaml"
np_dm_file="${tmp_dir}/np-dm.yaml"
np_mm_default_file="${tmp_dir}/np-mm-default.yaml"
np_mm_custom_port0_file="${tmp_dir}/np-mm-custom-port0.yaml"

render \
  --set observability.standaloneMonitoring.enabled=true \
  --set worker.networkPolicy.enabled=true \
  --set 'worker.networkPolicy.controlPlane[0].ipBlock.cidr=10.0.0.0/8' >"${np_worker_default_file}"

render \
  --set observability.standaloneMonitoring.enabled=true \
  --set worker.networkPolicy.enabled=true \
  --set worker.securePort=35443 \
  --set 'worker.networkPolicy.controlPlane[0].ipBlock.cidr=10.0.0.0/8' >"${np_worker_custom_file}"

render \
  --set observability.standaloneMonitoring.enabled=true \
  --set deviceManager.networkPolicy.enabled=true \
  --set deviceManager.securePort=33443 >"${np_dm_file}"

render \
  --set observability.standaloneMonitoring.enabled=true \
  --set modelManager.networkPolicy.enabled=true >"${np_mm_default_file}"

render \
  --set observability.standaloneMonitoring.enabled=true \
  --set modelManager.networkPolicy.enabled=true \
  --set modelManager.securePort=34444 \
  --set modelManager.port=0 >"${np_mm_custom_port0_file}"

python3 - \
  "${np_worker_default_file}" \
  "${np_worker_custom_file}" \
  "${np_dm_file}" \
  "${np_mm_default_file}" \
  "${np_mm_custom_port0_file}" <<'PY'
import re, sys, yaml

worker_default_path, worker_custom_path, dm_path, mm_default_path, mm_custom_path = sys.argv[1:6]


def find_source_doc(path, source_suffix, kind):
    with open(path, "r", encoding="utf-8") as f:
        raw = f.read()
    matches = []
    for chunk in re.split(r'(?m)^---\s*$', raw):
        chunk = chunk.strip()
        if not chunk:
            continue
        m = re.search(r'(?m)^#\s*Source:\s*(\S+)\s*$', chunk)
        if not m or not m.group(1).endswith(source_suffix):
            continue
        doc = yaml.safe_load(chunk)
        if doc and doc.get("kind") == kind:
            matches.append(doc)
    assert len(matches) == 1, f"expected 1 {kind} from {source_suffix} in {path}, got {len(matches)}"
    return matches[0]


def has_prom_ingress_on_port(np_doc, port):
    for rule in np_doc.get("spec", {}).get("ingress", []):
        from_prom = any(
            (peer.get("podSelector", {}).get("matchLabels") or {}).get("app.kubernetes.io/component") == "prometheus"
            and (peer.get("podSelector", {}).get("matchLabels") or {}).get("app.kubernetes.io/name")
            == "gpustack-operator-prometheus"
            for peer in rule.get("from", [])
        )
        port_match = any(
            p.get("protocol") == "TCP" and p.get("port") == port
            for p in rule.get("ports", [])
        )
        if from_prom and port_match:
            return True
    return False


# 6a. Worker NetworkPolicy on default securePort=31443 and custom securePort=35443.
w_default_np = find_source_doc(worker_default_path, "templates/worker/networkpolicy.yaml", "NetworkPolicy")
assert has_prom_ingress_on_port(w_default_np, 31443), "worker NetworkPolicy missing Prometheus TCP port 31443"

w_custom_np = find_source_doc(worker_custom_path, "templates/worker/networkpolicy.yaml", "NetworkPolicy")
assert has_prom_ingress_on_port(w_custom_np, 35443), "worker NetworkPolicy missing Prometheus TCP port 35443"

# 6b. Device Manager NetworkPolicy on custom securePort=33443.
dm_np = find_source_doc(dm_path, "templates/device-manager/networkpolicy.yaml", "NetworkPolicy")
assert has_prom_ingress_on_port(dm_np, 33443), "device-manager NetworkPolicy missing Prometheus TCP port 33443"

# 6b. Model Manager NetworkPolicy & Service on default securePort=32444 and port=32445.
mm_default_np = find_source_doc(mm_default_path, "templates/model-manager/networkpolicy.yaml", "NetworkPolicy")
assert has_prom_ingress_on_port(mm_default_np, 32444), (
    "model-manager NetworkPolicy missing Prometheus TCP port 32444"
)
mm_default_ports = {
    p.get("port")
    for rule in mm_default_np["spec"]["ingress"]
    for p in rule.get("ports", [])
}
assert 32445 in mm_default_ports, "model-manager NetworkPolicy missing default peer port 32445"

mm_default_svc = find_source_doc(mm_default_path, "templates/model-manager/service.yaml", "Service")
svc_ann = mm_default_svc["metadata"].get("annotations", {})
assert svc_ann.get("prometheus.io/scrape") == "true"
assert svc_ann.get("prometheus.io/port") == "32444"
assert svc_ann.get("prometheus.io/path") == "/metrics"
assert svc_ann.get("prometheus.io/scheme") == "https"

# 6c. Model Manager NetworkPolicy & Service on custom securePort=34444 with port=0.
mm_custom_np = find_source_doc(mm_custom_path, "templates/model-manager/networkpolicy.yaml", "NetworkPolicy")
assert has_prom_ingress_on_port(mm_custom_np, 34444), (
    "model-manager NetworkPolicy missing Prometheus TCP port 34444 when modelManager.port=0"
)
mm_custom_ports = {
    p.get("port")
    for rule in mm_custom_np["spec"]["ingress"]
    for p in rule.get("ports", [])
}
assert mm_custom_ports == {34444}, (
    f"model-manager NetworkPolicy with port=0 should only allow securePort 34444, got {mm_custom_ports}"
)

mm_custom_svc = find_source_doc(mm_custom_path, "templates/model-manager/service.yaml", "Service")
assert mm_custom_svc["metadata"].get("annotations", {}).get("prometheus.io/port") == "34444"
PY

# 7. Device Manager telemetry & topology opt-out flags across both hardware and mock DaemonSets.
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
