package observability

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func mustCounter(t *testing.T, r *Registry, name, help string, labels ...string) *CounterVec {
	t.Helper()
	c, err := r.Counter(name, help, labels...)
	if err != nil {
		t.Fatalf("Counter(%q) error = %v", name, err)
	}
	return c
}

func TestCounterRendersPrometheusText(t *testing.T) {
	registry := NewRegistry()
	selections := mustCounter(t, registry, "wayfinder_test_selections_total", "Test selections.", "peer", "strategy")
	selections.Inc("peer-A", "wayfinder")
	selections.Inc("peer-A", "wayfinder")
	selections.Inc("peer-B", "baseline-first")

	body, err := registry.Gather()
	if err != nil {
		t.Fatalf("Gather() error = %v", err)
	}
	for _, want := range []string{
		"# HELP wayfinder_test_selections_total Test selections.",
		"# TYPE wayfinder_test_selections_total counter",
		`wayfinder_test_selections_total{peer="peer-A",strategy="wayfinder"} 2`,
		`wayfinder_test_selections_total{peer="peer-B",strategy="baseline-first"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q in:\n%s", want, body)
		}
	}
}

func TestCounterRejectsNegativeAndWrongLabelCounts(t *testing.T) {
	registry := NewRegistry()
	counter := mustCounter(t, registry, "wayfinder_test_counter_total", "Test counter.", "peer")

	// A negative Add must be rejected outright and must not create a series.
	counter.Add(-5, "peer-A")
	if _, err := registry.Value("wayfinder_test_counter_total", "peer-A"); err == nil {
		t.Fatal("a rejected negative Add created a series")
	}

	counter.Inc("peer-A")
	value, err := registry.Value("wayfinder_test_counter_total", "peer-A")
	if err != nil {
		t.Fatalf("Value() error = %v", err)
	}
	if value != 1 {
		t.Fatalf("counter = %v, want 1", value)
	}
	// A later negative Add must not decrease an existing counter.
	counter.Add(-5, "peer-A")
	value, _ = registry.Value("wayfinder_test_counter_total", "peer-A")
	if value != 1 {
		t.Fatalf("counter = %v after a rejected Add, want 1", value)
	}

	// A wrong label count must be ignored rather than panicking.
	counter.Inc("peer-A", "extra")
	counter.Inc()
	body, _ := registry.Gather()
	if strings.Count(body, "wayfinder_test_counter_total{") != 1 {
		t.Fatalf("invalid label sets created extra series:\n%s", body)
	}
}

func TestGaugeSetAndDelete(t *testing.T) {
	registry := NewRegistry()
	gauge, err := registry.Gauge("wayfinder_test_gauge", "Test gauge.", "peer")
	if err != nil {
		t.Fatalf("Gauge() error = %v", err)
	}
	gauge.Set(0.25, "peer-A")
	body, _ := registry.Gather()
	if !strings.Contains(body, `wayfinder_test_gauge{peer="peer-A"} 0.25`) {
		t.Fatalf("gauge not rendered:\n%s", body)
	}
	gauge.Delete("peer-A")
	body, _ = registry.Gather()
	if strings.Contains(body, `wayfinder_test_gauge{peer="peer-A"}`) {
		t.Fatalf("deleted gauge still rendered:\n%s", body)
	}
}

func TestHistogramBucketsAreCumulative(t *testing.T) {
	registry := NewRegistry()
	histogram, err := registry.Histogram("wayfinder_test_duration_seconds", "Test duration.",
		[]float64{0.1, 0.5, 1}, "peer")
	if err != nil {
		t.Fatalf("Histogram() error = %v", err)
	}
	histogram.Observe(0.05, "peer-A")
	histogram.Observe(0.4, "peer-A")
	histogram.Observe(2.0, "peer-A")

	body, _ := registry.Gather()
	for _, want := range []string{
		`wayfinder_test_duration_seconds_bucket{peer="peer-A",le="0.1"} 1`,
		`wayfinder_test_duration_seconds_bucket{peer="peer-A",le="0.5"} 2`,
		`wayfinder_test_duration_seconds_bucket{peer="peer-A",le="1"} 2`,
		`wayfinder_test_duration_seconds_bucket{peer="peer-A",le="+Inf"} 3`,
		`wayfinder_test_duration_seconds_count{peer="peer-A"} 3`,
		`wayfinder_test_duration_seconds_sum{peer="peer-A"} 2.45`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("missing %q in:\n%s", want, body)
		}
	}
}

func TestRegistryRejectsInvalidDefinitions(t *testing.T) {
	registry := NewRegistry()
	if _, err := registry.Counter("1bad-name", "help"); err == nil {
		t.Fatal("expected an error for an invalid metric name")
	}
	if _, err := registry.Counter("wayfinder_ok_total", ""); err == nil {
		t.Fatal("expected an error for a missing help string")
	}
	if _, err := registry.Counter("wayfinder_ok_total", "help", "peer", "peer"); err == nil {
		t.Fatal("expected an error for duplicate label names")
	}
	if _, err := registry.Histogram("wayfinder_hist", "help", []float64{1, 0.5}); err == nil {
		t.Fatal("expected an error for non-increasing buckets")
	}
	if _, err := registry.Counter("wayfinder_ok_total", "help"); err != nil {
		t.Fatalf("first registration failed: %v", err)
	}
	if _, err := registry.Counter("wayfinder_ok_total", "help"); err == nil {
		t.Fatal("expected an error when registering a duplicate name")
	}
}

func TestHandlerServesExpositionContentType(t *testing.T) {
	metrics := MustNewWayfinderMetrics()
	metrics.RecordSelection("peer-A", "wayfinder", nil)

	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	metrics.Handler().ServeHTTP(recorder, request)

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", recorder.Code)
	}
	if got := recorder.Header().Get("Content-Type"); got != ContentType {
		t.Fatalf("content type = %q, want %q", got, ContentType)
	}
	body := recorder.Body.String()
	if !strings.Contains(body, MetricPeerSelections) {
		t.Fatalf("scrape does not contain %s:\n%s", MetricPeerSelections, body)
	}

	recorder = httptest.NewRecorder()
	metrics.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/metrics", nil))
	if recorder.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST status = %d, want 405", recorder.Code)
	}
}

func TestWayfinderMetricsScrapeCoversDocumentedMetrics(t *testing.T) {
	metrics := MustNewWayfinderMetrics()
	metrics.RecordSelection("peer-A", "wayfinder", []PeerScoreSample{
		{PeerID: "peer-A", Score: 0.25, Eligible: true},
		{PeerID: "peer-B", Score: 0, Eligible: false},
	})
	metrics.RecordRegistryFallback("no eligible peers")
	metrics.RecordSelectionFailure("bad request")
	metrics.RecordPeerLatency("peer-A", 12*time.Millisecond)
	metrics.RecordTransferAttempt("peer-A", "wayfinder", 30*time.Millisecond, 1024, true, "")
	metrics.RecordTransferAttempt("peer-B", "wayfinder", 0, 0, false, "http_503")
	metrics.RecordFallback("wayfinder")
	metrics.SetPeersKnown(3)
	metrics.SetAgentReady("node-1", true)
	metrics.RecordPeerScrapeFailure("peer-C")
	metrics.RecordTelemetryCollectionFailure()

	body, err := metrics.Registry.Gather()
	if err != nil {
		t.Fatalf("Gather() error = %v", err)
	}
	documented := []string{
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
	for _, name := range documented {
		if !strings.Contains(body, "# TYPE "+name+" ") {
			t.Fatalf("metric %s missing from scrape:\n%s", name, body)
		}
	}

	// High-cardinality values must never appear as label values.
	for _, forbidden := range []string{"request_id", "image", "timestamp"} {
		if strings.Contains(body, forbidden+"=") {
			t.Fatalf("scrape contains high-cardinality label %q:\n%s", forbidden, body)
		}
	}

	if value, err := metrics.Registry.Value(MetricPeerScore, "peer-B"); err != nil || value != 0 {
		t.Fatalf("ineligible peer score = %v (err %v), want 0", value, err)
	}
	if value, err := metrics.Registry.Value(MetricPeerEligible, "peer-B"); err != nil || value != 0 {
		t.Fatalf("ineligible peer gauge = %v (err %v), want 0", value, err)
	}
	if value, err := metrics.Registry.Value(MetricPeerScore, "peer-A"); err != nil || value != 0.25 {
		t.Fatalf("eligible peer score = %v (err %v), want 0.25", value, err)
	}
}

func TestRegistryIsConcurrencySafe(t *testing.T) {
	metrics := MustNewWayfinderMetrics()
	var wg sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				metrics.RecordSelection("peer-A", "wayfinder", nil)
				metrics.RecordTransferAttempt("peer-A", "wayfinder", time.Millisecond, 10, true, "")
				metrics.RecordPeerLatency("peer-A", time.Duration(i)*time.Millisecond)
				if _, err := metrics.Registry.Gather(); err != nil {
					t.Errorf("Gather() error = %v", err)
					return
				}
			}
		}(worker)
	}
	wg.Wait()

	total, err := metrics.Registry.Value(MetricPeerSelections, "peer-A", "wayfinder")
	if err != nil {
		t.Fatalf("Value() error = %v", err)
	}
	if total != 8*200 {
		t.Fatalf("selections = %v, want %d", total, 8*200)
	}
}

func TestNilMetricsAreSafe(t *testing.T) {
	var metrics *WayfinderMetrics
	// Every recording helper must tolerate a nil receiver so callers do not
	// need nil checks on a disabled metrics endpoint.
	metrics.RecordSelection("peer-A", "wayfinder", nil)
	metrics.RecordRegistryFallback("reason")
	metrics.RecordSelectionFailure("reason")
	metrics.RecordPeerLatency("peer-A", time.Second)
	metrics.RecordTransferAttempt("peer-A", "wayfinder", time.Second, 1, true, "")
	metrics.RecordTransferAttempt("peer-A", "wayfinder", 0, 0, false, "reason")
	metrics.RecordFallback("wayfinder")
	metrics.SetPeersKnown(1)
	metrics.SetAgentReady("node", true)
	metrics.RecordPeerScrapeFailure("peer-A")
	metrics.RecordTelemetryCollectionFailure()
	if metrics.Handler() == nil {
		t.Fatal("nil metrics handler should still return a handler")
	}
}

func TestMetricNamesAreSorted(t *testing.T) {
	metrics := MustNewWayfinderMetrics()
	names := metrics.Registry.MetricNames()
	if len(names) == 0 {
		t.Fatal("no metrics registered")
	}
	for i := 1; i < len(names); i++ {
		if names[i-1] > names[i] {
			t.Fatalf("metric names are not sorted: %v", names)
		}
	}
}
