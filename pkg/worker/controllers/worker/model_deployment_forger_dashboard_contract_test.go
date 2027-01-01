package worker

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gpustack.ai/gpustack/pkg/utils/json"
)

type forgerDashboardDoc struct {
	Panels     []forgerDashboardPanel `json:"panels"`
	Templating struct {
		List []forgerDashboardTemplateVar `json:"list"`
	} `json:"templating"`
}

type forgerDashboardPanel struct {
	ID      int                     `json:"id"`
	Title   string                  `json:"title"`
	Targets []forgerDashboardTarget `json:"targets"`
	Panels  []forgerDashboardPanel  `json:"panels"`
}

type forgerDashboardTarget struct {
	Expr  string `json:"expr"`
	RefID string `json:"refId"`
}

type forgerDashboardTemplateVar struct {
	Name  string          `json:"name"`
	Query json.RawMessage `json:"query"`
}

type forgerPromQLRef struct {
	PanelID string
	Metric  string
	Labels  []string
}

var (
	forgerPromQLMetricRe = regexp.MustCompile(`\b(gpustack_forger_[a-zA-Z0-9_]+)\s*(?:\{([^}]*)\})?`)
	forgerPromQLLabelRe  = regexp.MustCompile(`([a-zA-Z_][a-zA-Z0-9_]*)\s*(?:=~?|!=~?)`)
	promDescFQNameRe     = regexp.MustCompile(`fqName:\s*"([^"]+)"`)
	promDescVarLabelsRe  = regexp.MustCompile(`variableLabels:\s*\{([^}]*)\}`)
	promDescConstLblsRe  = regexp.MustCompile(`constLabels:\s*\{([^}]*)\}`)
)

func extractForgerPromQLRefsFromExpr(panelID, expr string) []forgerPromQLRef {
	matches := forgerPromQLMetricRe.FindAllStringSubmatch(expr, -1)
	if len(matches) == 0 {
		return nil
	}
	refs := make([]forgerPromQLRef, 0, len(matches))
	for _, m := range matches {
		metric := m[1]
		var labels []string
		if len(m) > 2 && strings.TrimSpace(m[2]) != "" {
			seen := make(map[string]struct{})
			for _, lm := range forgerPromQLLabelRe.FindAllStringSubmatch(m[2], -1) {
				lbl := lm[1]
				if _, dup := seen[lbl]; dup {
					continue
				}
				seen[lbl] = struct{}{}
				labels = append(labels, lbl)
			}
			slices.Sort(labels)
		}
		refs = append(refs, forgerPromQLRef{
			PanelID: panelID,
			Metric:  metric,
			Labels:  labels,
		})
	}
	return refs
}

func extractForgerDashboardPromQLRefs(doc *forgerDashboardDoc) []forgerPromQLRef {
	var refs []forgerPromQLRef
	var walkPanels func(panels []forgerDashboardPanel)
	walkPanels = func(panels []forgerDashboardPanel) {
		for i := range panels {
			p := &panels[i]
			pid := strconv.Itoa(p.ID)
			for _, target := range p.Targets {
				if strings.TrimSpace(target.Expr) == "" {
					continue
				}
				refs = append(refs, extractForgerPromQLRefsFromExpr(pid, target.Expr)...)
			}
			if len(p.Panels) > 0 {
				walkPanels(p.Panels)
			}
		}
	}
	walkPanels(doc.Panels)

	for _, tv := range doc.Templating.List {
		if len(tv.Query) == 0 {
			continue
		}
		var qStr string
		if err := json.Unmarshal(tv.Query, &qStr); err == nil && qStr != "" {
			refs = append(refs, extractForgerPromQLRefsFromExpr("var:"+tv.Name, qStr)...)
			continue
		}
		var qObj struct {
			Query string `json:"query"`
		}
		if err := json.Unmarshal(tv.Query, &qObj); err == nil && qObj.Query != "" {
			refs = append(refs, extractForgerPromQLRefsFromExpr("var:"+tv.Name, qObj.Query)...)
		}
	}
	return refs
}

func parsePrometheusDescLabels(descStr string) (fqName string, labels map[string]struct{}, ok bool) {
	fqMatch := promDescFQNameRe.FindStringSubmatch(descStr)
	if len(fqMatch) < 2 {
		return "", nil, false
	}
	fqName = fqMatch[1]
	labels = make(map[string]struct{})
	if vm := promDescVarLabelsRe.FindStringSubmatch(descStr); len(vm) >= 2 {
		for _, tok := range strings.Split(vm[1], ",") {
			cleaned := strings.TrimSpace(tok)
			if cleaned == "" {
				continue
			}
			// client_golang formats unconstrained variable labels as bare names or "name=<constraint>".
			if eq := strings.IndexByte(cleaned, '='); eq >= 0 {
				cleaned = strings.TrimSpace(cleaned[:eq])
			}
			cleaned = strings.Trim(cleaned, `"`)
			if cleaned != "" {
				labels[cleaned] = struct{}{}
			}
		}
	}
	if cm := promDescConstLblsRe.FindStringSubmatch(descStr); len(cm) >= 2 {
		for _, tok := range strings.Split(cm[1], ",") {
			cleaned := strings.TrimSpace(tok)
			if cleaned == "" {
				continue
			}
			if eq := strings.IndexByte(cleaned, '='); eq >= 0 {
				cleaned = strings.TrimSpace(cleaned[:eq])
			}
			cleaned = strings.Trim(cleaned, `"`)
			if cleaned != "" {
				labels[cleaned] = struct{}{}
			}
		}
	}
	return fqName, labels, true
}

func registeredForgerPrometheusCatalog() map[string]map[string]struct{} {
	catalog := make(map[string]map[string]struct{})
	collectors := make([]prometheus.Collector, 0, 1+len(ForgerMetricCollectors()))
	collectors = append(collectors, NewModelDeploymentForgerCollector(nil, nil, nil))
	collectors = append(collectors, ForgerMetricCollectors()...)

	recordDesc := func(name string, labels map[string]struct{}) {
		dst, ok := catalog[name]
		if !ok {
			dst = make(map[string]struct{}, len(labels))
			catalog[name] = dst
		}
		for k := range labels {
			dst[k] = struct{}{}
		}
	}

	for _, c := range collectors {
		_, isHist := c.(*prometheus.HistogramVec)
		_, isSingleHist := c.(prometheus.Histogram)
		ch := make(chan *prometheus.Desc, 64)
		go func() {
			c.Describe(ch)
			close(ch)
		}()
		for desc := range ch {
			fqName, labels, ok := parsePrometheusDescLabels(desc.String())
			if !ok {
				continue
			}
			recordDesc(fqName, labels)
			if isHist || isSingleHist {
				bucketLabels := make(map[string]struct{}, len(labels)+1)
				for k := range labels {
					bucketLabels[k] = struct{}{}
				}
				bucketLabels["le"] = struct{}{}
				recordDesc(fqName+"_bucket", bucketLabels)
				recordDesc(fqName+"_sum", labels)
				recordDesc(fqName+"_count", labels)
			}
		}
	}
	return catalog
}

func validateForgerDashboardContract(
	refs []forgerPromQLRef,
	catalog map[string]map[string]struct{},
) []string {
	var failures []string
	seen := make(map[string]struct{})
	for _, ref := range refs {
		exportedLabels, exists := catalog[ref.Metric]
		if !exists {
			msg := fmt.Sprintf("panel %s: missing exported metric %q", ref.PanelID, ref.Metric)
			if _, dup := seen[msg]; !dup {
				seen[msg] = struct{}{}
				failures = append(failures, msg)
			}
			continue
		}
		for _, lbl := range ref.Labels {
			if _, ok := exportedLabels[lbl]; !ok {
				msg := fmt.Sprintf(
					"panel %s: metric %q does not export label %q",
					ref.PanelID, ref.Metric, lbl,
				)
				if _, dup := seen[msg]; !dup {
					seen[msg] = struct{}{}
					failures = append(failures, msg)
				}
			}
		}
	}
	slices.Sort(failures)
	return failures
}

func loadForgerLiveDashboard(t *testing.T) *forgerDashboardDoc {
	t.Helper()
	dashboardPath := filepath.Join(
		"..", "..", "..", "..",
		"deploy", "gpustack-operator", "chart", "files", "dashboards", "forger-live-observability.json",
	)
	raw, err := os.ReadFile(dashboardPath)
	require.NoError(t, err, "read forger-live-observability.json")

	var doc forgerDashboardDoc
	require.NoError(t, json.Unmarshal(raw, &doc), "parse forger-live-observability.json")
	return &doc
}

func TestForgerDashboardPromQLContract(t *testing.T) {
	t.Parallel()

	doc := loadForgerLiveDashboard(t)
	refs := extractForgerDashboardPromQLRefs(doc)
	require.NotEmpty(t, refs, "dashboard must reference gpustack_forger_* metrics")

	catalog := registeredForgerPrometheusCatalog()
	require.NotEmpty(t, catalog, "registered Prometheus collectors must describe gpustack_forger_* metrics")

	// Verify Panel 304 (Evolution progress / active_artifact) is explicitly covered.
	panel304Metrics := make(map[string]struct{})
	for _, ref := range refs {
		if ref.PanelID == "304" {
			panel304Metrics[ref.Metric] = struct{}{}
		}
	}
	assert.Contains(t, panel304Metrics, "gpustack_forger_active_artifact", "Panel 304 must reference gpustack_forger_active_artifact")
	assert.Contains(t, panel304Metrics, "gpustack_forger_active_generation", "Panel 304 must reference gpustack_forger_active_generation")

	failures := validateForgerDashboardContract(refs, catalog)
	assert.Empty(t, failures, "forger-live-observability.json drifted from registered Prometheus collectors")
}

func TestForgerDashboardPromQLContract_NegativeDriftDetection(t *testing.T) {
	t.Parallel()

	baseCatalog := registeredForgerPrometheusCatalog()

	cases := []struct {
		name           string
		refs           []forgerPromQLRef
		dropMetric     string
		dropLabelOn    string
		dropLabelName  string
		wantSubstrings []string
	}{
		{
			name: "missing metric in panel 304 reports panel ID and metric name",
			refs: extractForgerPromQLRefsFromExpr(
				"304",
				`max by (forger_namespace, role) (gpustack_forger_renamed_speedup{forger_namespace=~"$forger_namespace",role=~"$role"})`,
			),
			wantSubstrings: []string{"panel 304", "gpustack_forger_renamed_speedup"},
		},
		{
			name: "missing label matcher in panel 304 reports panel ID, metric, and label",
			refs: extractForgerPromQLRefsFromExpr(
				"304",
				`max by (forger_namespace, role) (gpustack_forger_active_artifact{forger_namespace=~"$forger_namespace",bogus_label="1"})`,
			),
			wantSubstrings: []string{"panel 304", "gpustack_forger_active_artifact", "bogus_label"},
		},
		{
			name: "dropped exported metric from collector catalog fails panel 304",
			refs: extractForgerPromQLRefsFromExpr(
				"304",
				`sum(gpustack_forger_active_artifact{forger_namespace=~"$forger_namespace",role=~"$role"})`,
			),
			dropMetric:     "gpustack_forger_active_artifact",
			wantSubstrings: []string{"panel 304", "gpustack_forger_active_artifact"},
		},
		{
			name: "dropped exported label from collector catalog fails panel 104",
			refs: extractForgerPromQLRefsFromExpr(
				"104",
				`max(gpustack_forger_kernel_best_speedup{forger_namespace=~"$forger_namespace",role=~"$role"})`,
			),
			dropLabelOn:    "gpustack_forger_kernel_best_speedup",
			dropLabelName:  "role",
			wantSubstrings: []string{"panel 104", "gpustack_forger_kernel_best_speedup", "role"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			catalog := make(map[string]map[string]struct{}, len(baseCatalog))
			for metric, labels := range baseCatalog {
				if metric == tc.dropMetric {
					continue
				}
				cp := make(map[string]struct{}, len(labels))
				for l := range labels {
					if metric == tc.dropLabelOn && l == tc.dropLabelName {
						continue
					}
					cp[l] = struct{}{}
				}
				catalog[metric] = cp
			}

			failures := validateForgerDashboardContract(tc.refs, catalog)
			require.NotEmpty(t, failures, "expected drift detection failure")
			joined := strings.Join(failures, "\n")
			for _, sub := range tc.wantSubstrings {
				assert.Contains(t, joined, sub)
			}
		})
	}
}
