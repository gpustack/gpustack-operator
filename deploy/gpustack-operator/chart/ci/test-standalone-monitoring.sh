#!/usr/bin/env bash

set -o errexit
set -o nounset
set -o pipefail

chart_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)"
helm_bin="${HELM_BIN:-helm}"

function render() {
  "${helm_bin}" template gpustack-operator "${chart_dir}" --kube-version 1.33.0 "$@"
}

# 1. Verify the shared Grafana dashboard JSON parses cleanly and uses uid: prometheus.
python3 - "${chart_dir}/files/dashboards/forger-live-observability.json" <<'PY'
import json, sys
with open(sys.argv[1], "r", encoding="utf-8") as f:
    doc = json.load(f)
assert doc["uid"] == "gpustack-forger-live-observability"
assert doc["id"] is None, doc["id"]
assert doc["refresh"] == "15s", doc["refresh"]
assert isinstance(doc["version"], int) and doc["version"] >= 1, doc["version"]
var_names = [v["name"] for v in doc["templating"]["list"]]
assert var_names == ["forger_namespace", "target_id", "role"], var_names

rows_by_title = {}
all_panels = []
for p in doc["panels"]:
    if p.get("type") == "row":
        rows_by_title[p["title"]] = p
        all_panels.extend(p.get("panels", []))
    else:
        all_panels.append(p)

assert rows_by_title["$target_id"].get("repeat") == "target_id"
assert rows_by_title["Diagnostics"].get("collapsed") is True
assert len(all_panels) == 17, len(all_panels)

by_title = {}
for p in all_panels:
    by_title[p["title"]] = p
    assert p["datasource"]["uid"] == "prometheus", p["title"]
    for t in p.get("targets", []):
        assert t["datasource"]["uid"] == "prometheus", p["title"]
        expr = t["expr"]
        if "increase(" in expr:
            assert "sum by (" in expr, f"panel {p['title']} increase() query must aggregate with sum by (...) across worker pod restarts"
            assert "max by (" not in expr.replace("max by (target_id, stage)", ""), (
                f"panel {p['title']} must not wrap increase() in max by (...), which drops increments across leader restarts"
            )
        else:
            assert ("max by (" in expr) or ("max(" in expr), f"panel {p['title']} missing defensive max aggregation"
    if p["type"] == "timeseries":
        custom = p.get("fieldConfig", {}).get("defaults", {}).get("custom", {})
        assert custom.get("spanNulls") is True, f"timeseries {p['title']} missing spanNulls"
        assert custom.get("lineInterpolation") == "smooth", f"timeseries {p['title']} missing smooth interpolation"

assert len(all_panels) == len(by_title), "duplicate panel titles detected in dashboard"

fleet_panel = by_title["Fleet"]
assert fleet_panel["type"] == "table"
assert len(fleet_panel["targets"]) >= 3
assert "group_left (mode, engine, arch)" in fleet_panel["targets"][0]["expr"]
assert "group_left (phase)" in fleet_panel["targets"][0]["expr"]
fleet_overrides = {
    o["matcher"]["options"]: o["properties"]
    for o in fleet_panel["fieldConfig"]["overrides"]
    if o.get("matcher", {}).get("id") == "byName"
}
target_links = [prop["value"] for prop in fleet_overrides["Target"] if prop["id"] == "links"]
assert target_links and "var-target_id=${__value.raw}" in target_links[0][0]["url"]
slo_mappings = [prop["value"] for prop in fleet_overrides["SLO"] if prop["id"] == "mappings"][0][0]["options"]
assert slo_mappings["0"]["text"] == "BELOW", slo_mappings
assert slo_mappings["1"]["text"] == "MET", slo_mappings

for title in ("Forging", "Promoting", "Below SLO", "Best Speedup", "Total Tokens", "Total Cost", "Evolution"):
    assert by_title[title]["type"] == "stat", title
for title in ("Forging Kernels", "Warnings"):
    assert by_title[title]["type"] == "table", title

kernels_panel = by_title["Forging Kernels"]
kernels_targets = {t["refId"]: t["expr"] for t in kernels_panel["targets"]}
assert "gpustack_forger_kernel_best_speedup" in kernels_targets["Priority"]
assert ">= bool 0" in kernels_targets["Priority"]
assert ">= bool 1.05" in kernels_targets["Priority"]
assert "gpustack_forger_kernel_share_ratio" in kernels_targets["Priority"]
kernels_overrides = {
    o["matcher"]["options"]: o["properties"]
    for o in kernels_panel["fieldConfig"]["overrides"]
    if o.get("matcher", {}).get("id") == "byName"
}
priority_mappings = [prop["value"] for prop in kernels_overrides["Priority"] if prop["id"] == "mappings"][0][0]["options"]
assert priority_mappings["0"]["text"] == "OBS", priority_mappings
assert priority_mappings["1"]["text"] == "HOT", priority_mappings
assert priority_mappings["2"]["text"] == "WIN", priority_mappings

warnings_organize = [
    tr["options"] for tr in by_title["Warnings"]["transformations"] if tr.get("id") == "organize"
][0]
assert warnings_organize["excludeByName"].get("target") is True, warnings_organize
assert warnings_organize["renameByName"].get("target_id") == "Target", warnings_organize
for title in (
    "Forging Spend",
    "SLO TTFT (ms)",
    "SLO ITL (ms)",
    "Serving Goodput",
    "Speedup & Hits",
    "LLM Speed (tok/s)",
    "Cumulative Phase Time",
):
    assert by_title[title]["type"] == "timeseries", title
for title in ("SLO TTFT (ms)", "SLO ITL (ms)"):
    obs = [t for t in by_title[title]["targets"] if t["refId"] == "Observed"][0]
    assert "avg_over_time(" in obs["expr"], (title, obs["expr"])
goodput_panel = by_title["Serving Goodput"]
assert len(goodput_panel["targets"]) == 1, goodput_panel["targets"]
assert goodput_panel["targets"][0]["refId"] == "GenTPS"
assert "avg_over_time(" in goodput_panel["targets"][0]["expr"]
assert not any(
    prop.get("id") == "custom.axisPlacement" and prop.get("value") == "right"
    for ov in goodput_panel.get("fieldConfig", {}).get("overrides", [])
    for prop in ov.get("properties", [])
), goodput_panel["fieldConfig"]["overrides"]
PY

# 2. Default render must emit ZERO Prometheus or Grafana workloads/resources.
disabled="$(render)"
if grep -Fq 'Source: gpustack-operator/templates/monitoring/' <<<"${disabled}"; then
  echo "default render unexpectedly emitted standalone monitoring resources" >&2
  exit 1
fi

# 3. Opt-in render must emit Prometheus v3.5.1 and Grafana 12.2.4 with Forger dashboard and worker HTTPS scrape.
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
  'gpustack-forger-live-observability'; do
  if ! grep -Fq "${needle}" <<<"${enabled}"; then
    echo "opt-in render missing expected fragment: ${needle}" >&2
    exit 1
  fi
done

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

# 6. Custom CA, retention, and anonymousAuth=false must render cleanly.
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

echo "test-standalone-monitoring: OK"
