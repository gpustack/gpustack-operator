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
assert var_names == ["forger_namespace", "forger", "target", "role"], var_names
assert len(doc["panels"]) >= 11
for p in doc["panels"]:
    assert p["datasource"]["uid"] == "prometheus"
    for t in p.get("targets", []):
        assert t["datasource"]["uid"] == "prometheus"
        assert "max by (" in t["expr"], f"panel {p['title']} missing defensive max by"
active_panel = doc["panels"][0]
assert active_panel["title"] == "Active Forgers"
assert len(active_panel["targets"]) == 1, "Active Forgers table must use a single joined query"
assert "group_left (mode, engine, arch)" in active_panel["targets"][0]["expr"]
assert "group_left (phase)" in active_panel["targets"][0]["expr"]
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

echo "test-standalone-monitoring: OK"
