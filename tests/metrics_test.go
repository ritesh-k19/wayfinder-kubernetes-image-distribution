package tests

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"wayfinder/internal/agent"
	"wayfinder/internal/config"
	"wayfinder/internal/k8s"
	"wayfinder/internal/models"
	"wayfinder/internal/observability"
	"wayfinder/internal/scoring"
)

// newMetricsTestServer builds an agent HTTP server with one ready peer that
// advertises ubuntu:24.04, mirroring the fixtures in agent_test.go.
func newMetricsTestServer(t *testing.T, nodeName string) (*agent.Server, *agent.PeerTable) {
	t.Helper()
	cfg := config.DefaultConfig()
	table := agent.NewPeerTable()
	collector := k8s.NewNodeCollector(nil, nodeName, "10.244.1.1")
	server := agent.NewServer(collector, table, scoring.NewEngine(cfg.Scoring), nodeName, 0)

	table.RecordTelemetrySuccess("worker-2", k8s.NodeTelemetrySnapshot{
		NodeName:       "worker-2",
		PodIP:          "10.244.2.2",
		Locality:       models.Locality{Region: "default-region", Zone: "default-zone", Rack: "worker-2"},
		Health:         models.HealthHealthy,
		ReadyCondition: true,
		CPUPercent:     15.0,
		MemoryPercent:  20.0,
		AvailableImages: map[string]models.ContainerImage{
			"ubuntu:24.04": {Name: "ubuntu", Tag: "24.04"},
		},
	}, 5.0)
	return server, table
}

func readScrape(t *testing.T, handler http.Handler) string {
	t.Helper()
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("/metrics status = %d, want 200", recorder.Code)
	}
	return recorder.Body.String()
}

func selectPeer(t *testing.T, handler http.Handler, image string) agent.SelectPeerResponse {
	t.Helper()
	body, err := json.Marshal(agent.SelectPeerRequest{Image: image})
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/select-peer", bytes.NewReader(body)))
	if recorder.Code != http.StatusOK {
		t.Fatalf("select-peer status = %d, want 200: %s", recorder.Code, recorder.Body.String())
	}
	var decision agent.SelectPeerResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &decision); err != nil {
		t.Fatalf("decode select-peer response: %v", err)
	}
	return decision
}

// documentedAgentMetrics must match the table in docs/benchmark.md and the
// Grafana dashboard so documentation cannot drift from the implementation.
var documentedAgentMetrics = []string{
	observability.MetricPeerSelections,
	observability.MetricSelectionFailures,
	observability.MetricRegistryFallbacks,
	observability.MetricTransferDuration,
	observability.MetricTransferFailures,
	observability.MetricTransferBytes,
	observability.MetricFallbacks,
	observability.MetricPeerLatency,
	observability.MetricPeerScore,
	observability.MetricPeerEligible,
	observability.MetricPeersKnown,
	observability.MetricAgentReady,
	observability.MetricPeerScrapeFailures,
	observability.MetricTelemetryCollectErr,
}

func TestAgentExposesPrometheusMetricsEndpoint(t *testing.T) {
	server, _ := newMetricsTestServer(t, "worker-1")

	decision := selectPeer(t, server.Handler(), "ubuntu:24.04")
	if decision.SelectedPeer != "worker-2" {
		t.Fatalf("selected peer = %q, want worker-2", decision.SelectedPeer)
	}

	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("/metrics status = %d, want 200", recorder.Code)
	}
	if got := recorder.Header().Get("Content-Type"); got != observability.ContentType {
		t.Fatalf("/metrics content type = %q, want %q", got, observability.ContentType)
	}

	body := readScrape(t, server.Handler())
	for _, name := range documentedAgentMetrics {
		if !strings.Contains(body, "# TYPE "+name+" ") {
			t.Fatalf("documented metric %s missing from scrape:\n%s", name, body)
		}
	}

	if !strings.Contains(body, `wayfinder_peer_selections_total{peer="worker-2",strategy="wayfinder"} 1`) {
		t.Fatalf("selection not recorded in the scrape:\n%s", body)
	}
	if !strings.Contains(body, `wayfinder_peer_eligible{peer="worker-2"} 1`) {
		t.Fatalf("eligible peer gauge not recorded:\n%s", body)
	}
	// The peer-table size is published by the /peers path.
	peersRecorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(peersRecorder, httptest.NewRequest(http.MethodGet, "/peers", nil))
	if peersRecorder.Code != http.StatusOK {
		t.Fatalf("/peers status = %d, want 200", peersRecorder.Code)
	}
	body = readScrape(t, server.Handler())
	if !strings.Contains(body, `wayfinder_peers_known 1`) {
		t.Fatalf("peer count gauge not recorded:\n%s", body)
	}
	// Image names and request details must never become label values.
	for _, forbidden := range []string{"image=", "ubuntu", "request_id="} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("scrape leaks high-cardinality value %q:\n%s", forbidden, body)
		}
	}
}

func TestAgentVersionedMetricsAliasMatchesShortPath(t *testing.T) {
	server, _ := newMetricsTestServer(t, "worker-1")

	short := httptest.NewRecorder()
	server.Handler().ServeHTTP(short, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	versioned := httptest.NewRecorder()
	server.Handler().ServeHTTP(versioned, httptest.NewRequest(http.MethodGet, "/api/v1/metrics", nil))

	if short.Code != http.StatusOK || versioned.Code != http.StatusOK {
		t.Fatalf("status codes = %d / %d, want 200", short.Code, versioned.Code)
	}
	if short.Body.String() != versioned.Body.String() {
		t.Fatal("/api/v1/metrics and /metrics returned different payloads")
	}
}

func TestAgentRegistryFallbackIsCounted(t *testing.T) {
	server, _ := newMetricsTestServer(t, "worker-1")

	decision := selectPeer(t, server.Handler(), "not-cached:1")
	if !decision.IsRegistryFallback {
		t.Fatal("expected a registry fallback for an uncached image")
	}

	body := readScrape(t, server.Handler())
	// A label-free counter is rendered as "name value".
	if !strings.Contains(body, observability.MetricRegistryFallbacks+" 1") {
		t.Fatalf("registry fallback not counted:\n%s", body)
	}
}

func TestAgentPublishesMeasuredPeerLatency(t *testing.T) {
	server, _ := newMetricsTestServer(t, "worker-1")

	// A successful selection publishes eligibility for the winning peer.
	selectPeer(t, server.Handler(), "ubuntu:24.04")
	if value, err := server.Metrics().Registry.Value(observability.MetricPeerEligible, "worker-2"); err != nil || value != 1 {
		t.Fatalf("eligible gauge after a successful selection = %v (err %v), want 1", value, err)
	}

	// /peers publishes live peer state into the scrape, including the most
	// recently measured round trip.
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/peers", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("/peers status = %d, want 200", recorder.Code)
	}
	body := readScrape(t, server.Handler())
	if !strings.Contains(body, `wayfinder_peer_latency_seconds{peer="worker-2"} 0.005`) {
		t.Fatalf("measured peer latency not published:\n%s", body)
	}
	if !strings.Contains(body, `wayfinder_peers_known 1`) {
		t.Fatalf("peer count gauge not published:\n%s", body)
	}
	if !strings.Contains(body, `wayfinder_peer_score{peer="worker-2"}`) {
		t.Fatalf("peer score gauge not published:\n%s", body)
	}
}

func TestAgentUnreadyPeerIsPublishedAsIneligible(t *testing.T) {
	server, _ := newMetricsTestServer(t, "worker-1")
	metrics := server.Metrics()

	// A peer that has never been scraped ready is published as ineligible by
	// the /peers path, without needing to wait for the failure threshold.
	table := agent.NewPeerTable()
	collector := k8s.NewNodeCollector(nil, "worker-1", "10.244.1.1")
	unreadyServer := agent.NewServer(collector, table, scoring.NewEngine(config.DefaultConfig().Scoring), "worker-1", 0)
	table.RegisterDiscovered(k8s.DiscoveredPeer{NodeName: "worker-3", PodIP: "10.244.3.3", Port: 8080})

	recorder := httptest.NewRecorder()
	unreadyServer.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/peers", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("/peers status = %d, want 200", recorder.Code)
	}
	body := readScrape(t, unreadyServer.Handler())
	if !strings.Contains(body, `wayfinder_peer_eligible{peer="worker-3"} 0`) {
		t.Fatalf("discovered-but-unscraped peer not published as ineligible:\n%s", body)
	}
	if !strings.Contains(body, `wayfinder_peers_known 1`) {
		t.Fatalf("peer count gauge not published:\n%s", body)
	}
	_ = metrics
}

func TestSyncerRecordsPeerScrapeFailures(t *testing.T) {
	table := agent.NewPeerTable()
	metrics := observability.MustNewWayfinderMetrics()
	syncer := agent.NewSyncer(nil, table, time.Second)
	syncer.SetMetrics(metrics)

	// Port 1 on loopback refuses connections, so the poll fails for a real
	// reason and the failure path is exercised end to end.
	peer := k8s.DiscoveredPeer{NodeName: "worker-9", PodIP: "127.0.0.1", Port: 1}
	if err := syncer.PollPeer(context.Background(), peer); err == nil {
		t.Fatal("expected the poll against a closed port to fail")
	}

	body, err := metrics.Registry.Gather()
	if err != nil {
		t.Fatalf("Gather() error = %v", err)
	}
	if !strings.Contains(body, `wayfinder_peer_scrape_failures_total{peer="worker-9"} 1`) {
		t.Fatalf("scrape failure not recorded:\n%s", body)
	}
}
