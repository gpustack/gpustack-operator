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
var_names = [v["name"] for v in doc["templating"]["list"]]
assert var_names == ["forger_namespace", "target", "role"], var_names

all_panels = []
for p in doc["panels"]:
    if p.get("type") == "row":
        all_panels.extend(p.get("panels", []))
    else:
        all_panels.append(p)

assert len(all_panels) >= 16, len(all_panels)
by_title = {}
for p in all_panels:
    by_title[p["title"]] = p
    assert p["datasource"]["uid"] == "prometheus", p["title"]
    for t in p.get("targets", []):
        assert t["datasource"]["uid"] == "prometheus", p["title"]
        assert "max by (" in t["expr"], f"panel {p['title']} missing defensive max by"

active_panel = by_title["Active Forgers"]
assert len(active_panel["targets"]) >= 1
assert "group_left (mode, engine, arch)" in active_panel["targets"][0]["expr"]
assert "group_left (phase)" in active_panel["targets"][0]["expr"]
assert len(all_panels) == len(by_title), "duplicate panel titles detected in dashboard"
assert by_title["Active Warnings"]["type"] == "stat"
assert by_title["Warnings"]["type"] == "table"
assert by_title["Top Target Operators (Serving GPU Time >= 1%)"]["type"] == "table"
assert by_title["Full Operator Inventory (All Observed Op Families)"]["type"] == "table"
assert by_title["Total Tokens"]["type"] == "stat"
assert by_title["Total Cost"]["type"] == "stat"
assert by_title["Below SLO"]["type"] == "stat"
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
