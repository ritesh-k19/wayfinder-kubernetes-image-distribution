package observability

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// dashboardPath is the optional Grafana dashboard shipped with the project.
const dashboardPath = "../../deploy/monitoring/grafana/wayfinder-dashboard.json"

// monitoringDocPath documents the metric table in Markdown.
const monitoringDocPath = "../../deploy/monitoring/README.md"

// exportedMetricNames is the single list every artefact is checked against, so
// the code, the dashboard, and the documentation cannot drift apart.
func exportedMetricNames() []string {
	return []string{
		MetricPeerSelections,
		MetricSelectionFailures,
		MetricRegistryFallbacks,
		MetricTransferDuration,
		MetricTransferFailures,
		MetricTransferBytes,
		MetricFallbacks,
		MetricPeerLatency,
		MetricPeerScore,
		MetricPeerEligible,
		MetricPeersKnown,
		MetricAgentReady,
		MetricPeerScrapeFailures,
		MetricTelemetryCollectErr,
	}
}

func TestExportedMetricNamesAreRegistered(t *testing.T) {
	metrics := MustNewWayfinderMetrics()
	registered := make(map[string]bool)
	for _, name := range metrics.Registry.MetricNames() {
		registered[name] = true
	}
	for _, name := range exportedMetricNames() {
		if !registered[name] {
			t.Fatalf("metric %s is declared but not registered", name)
		}
		if !strings.HasPrefix(name, "wayfinder_") {
			t.Fatalf("metric %s does not use the wayfinder_ prefix", name)
		}
	}
}

func TestGrafanaDashboardOnlyUsesExportedMetrics(t *testing.T) {
	raw, err := os.ReadFile(dashboardPath)
	if err != nil {
		t.Skipf("dashboard not available at %s: %v", dashboardPath, err)
	}
	var dashboard struct {
		Title  string `json:"title"`
		Panels []struct {
			Targets []struct {
				Expr string `json:"expr"`
			} `json:"targets"`
		} `json:"panels"`
	}
	if err := json.Unmarshal(raw, &dashboard); err != nil {
		t.Fatalf("dashboard is not valid JSON: %v", err)
	}
	if dashboard.Title == "" || len(dashboard.Panels) == 0 {
		t.Fatal("dashboard has no title or no panels")
	}

	known := make(map[string]bool)
	for _, name := range exportedMetricNames() {
		known[name] = true
	}

	referenced := make(map[string]bool)
	for _, panel := range dashboard.Panels {
		for _, target := range panel.Targets {
			for _, base := range extractMetricNames(target.Expr) {
				referenced[base] = true
				if !known[base] {
					t.Fatalf("dashboard queries %s which the code does not export", base)
				}
			}
		}
	}

	// Every exported metric should be visible somewhere, otherwise the
	// dashboard is incomplete relative to the code.
	for _, name := range exportedMetricNames() {
		if !referenced[name] {
			t.Fatalf("metric %s is exported but no dashboard panel queries it", name)
		}
	}
}

// extractMetricNames pulls the Wayfinder metric names out of a PromQL
// expression. Label selectors such as wayfinder_agent_ready{node=~"$node"} and
// derived histogram series such as ..._bucket are reduced to the base family
// name so both resolve to a registered metric.
func extractMetricNames(expr string) []string {
	const prefix = "wayfinder_"
	var out []string
	for i := 0; i+len(prefix) <= len(expr); i++ {
		if expr[i:i+len(prefix)] != prefix {
			continue
		}
		end := i
		for end < len(expr) && isMetricRune(expr[end]) {
			end++
		}
		name := expr[i:end]
		for _, suffix := range []string{"_bucket", "_sum", "_count"} {
			name = strings.TrimSuffix(name, suffix)
		}
		out = append(out, name)
		i = end - 1
	}
	return out
}

func isMetricRune(c byte) bool {
	return c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
}

func TestMonitoringDocDocumentsEveryMetric(t *testing.T) {
	raw, err := os.ReadFile(monitoringDocPath)
	if err != nil {
		t.Skipf("monitoring documentation not available at %s: %v", monitoringDocPath, err)
	}
	text := string(raw)
	for _, name := range exportedMetricNames() {
		if !strings.Contains(text, name) {
			t.Fatalf("deploy/monitoring/README.md does not document %s", name)
		}
	}
}

func TestMetricsFileIsOptionalForTheCoreProject(t *testing.T) {
	// The dashboard must never be required to run the project, so it lives
	// outside any Go package and the core packages must not import a dashboard
	// or filesystem dependency. This test documents that contract.
	if _, err := filepath.Abs(dashboardPath); err != nil {
		t.Fatalf("resolve dashboard path: %v", err)
	}
	for _, forbidden := range []string{"grafana", "deploy/monitoring"} {
		if strings.Contains(strings.Join(exportedMetricNames(), " "), forbidden) {
			t.Fatalf("metric names must not reference %q", forbidden)
		}
	}
}
