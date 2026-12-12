package observability

import (
	"fmt"
	"net/http"
	"time"
)

// Strategy label values. These mirror the transfer strategies already defined
// in internal/transfer so a scrape can be joined to benchmark results.
const (
	StrategyAdaptive      = "wayfinder"
	StrategyBaselineFirst = "baseline-first"
	StrategyBaselineRand  = "baseline-random"
)

// MetricNames used by Wayfinder. They are declared as constants so the
// Prometheus scrape output, the Grafana dashboard, and the documentation cannot
// drift apart.
const (
	MetricPeerSelections      = "wayfinder_peer_selections_total"
	MetricSelectionFailures   = "wayfinder_selection_failures_total"
	MetricRegistryFallbacks   = "wayfinder_registry_fallbacks_total"
	MetricTransferDuration    = "wayfinder_transfer_duration_seconds"
	MetricTransferFailures    = "wayfinder_transfer_failures_total"
	MetricTransferBytes       = "wayfinder_transfer_bytes_total"
	MetricFallbacks           = "wayfinder_transfer_fallbacks_total"
	MetricPeerLatency         = "wayfinder_peer_latency_seconds"
	MetricPeerScore           = "wayfinder_peer_score"
	MetricPeerEligible        = "wayfinder_peer_eligible"
	MetricPeersKnown          = "wayfinder_peers_known"
	MetricAgentReady          = "wayfinder_agent_ready"
	MetricPeerScrapeFailures  = "wayfinder_peer_scrape_failures_total"
	MetricTelemetryCollectErr = "wayfinder_telemetry_collection_failures_total"
)

// WayfinderMetrics bundles the metric families used across the agent and the
// experiment/benchmark layers. Label sets are deliberately low cardinality:
// peer id, strategy, scenario, and a small closed set of reasons. Request IDs,
// image names, and timestamps are never used as labels.
type WayfinderMetrics struct {
	Registry *Registry

	PeerSelections     *CounterVec
	SelectionFailures  *CounterVec
	RegistryFallbacks  *CounterVec
	TransferDuration   *HistogramVec
	TransferFailures   *CounterVec
	TransferBytes      *CounterVec
	Fallbacks          *CounterVec
	PeerLatency        *GaugeVec
	PeerScore          *GaugeVec
	PeerEligible       *GaugeVec
	PeersKnown         *GaugeVec
	AgentReady         *GaugeVec
	PeerScrapeFailures *CounterVec
	TelemetryCollect   *CounterVec
}

// NewWayfinderMetrics registers the full metric set on a new registry.
func NewWayfinderMetrics() (*WayfinderMetrics, error) {
	metrics := &WayfinderMetrics{Registry: NewRegistry()}
	if err := metrics.register(); err != nil {
		return nil, err
	}
	return metrics, nil
}

// MustNewWayfinderMetrics is the convenience constructor for call sites where a
// registration failure is a programming error. The names are compile-time
// constants, so this cannot fail at runtime.
func MustNewWayfinderMetrics() *WayfinderMetrics {
	metrics, err := NewWayfinderMetrics()
	if err != nil {
		panic(fmt.Sprintf("registering wayfinder metrics: %v", err))
	}
	return metrics
}

func (m *WayfinderMetrics) register() error {
	var err error
	registry := m.Registry

	if m.PeerSelections, err = registry.Counter(MetricPeerSelections,
		"Peer selections by winning peer and selection strategy.", "peer", "strategy"); err != nil {
		return err
	}
	if m.SelectionFailures, err = registry.Counter(MetricSelectionFailures,
		"Selection requests that produced no usable peer decision, by reason.", "reason"); err != nil {
		return err
	}
	if m.RegistryFallbacks, err = registry.Counter(MetricRegistryFallbacks,
		"Decisions that fell back to the central registry instead of a peer."); err != nil {
		return err
	}
	if m.TransferDuration, err = registry.Histogram(MetricTransferDuration,
		"Measured HTTP image transfer duration in seconds, by peer and strategy.",
		DefaultBuckets, "peer", "strategy"); err != nil {
		return err
	}
	if m.TransferFailures, err = registry.Counter(MetricTransferFailures,
		"Failed image transfer attempts, by peer and failure reason.", "peer", "reason"); err != nil {
		return err
	}
	if m.TransferBytes, err = registry.Counter(MetricTransferBytes,
		"Bytes served by image transfer attempts, by peer and strategy.", "peer", "strategy"); err != nil {
		return err
	}
	if m.Fallbacks, err = registry.Counter(MetricFallbacks,
		"Requests that required an additional peer attempt after the first choice failed.",
		"strategy"); err != nil {
		return err
	}
	if m.PeerLatency, err = registry.Gauge(MetricPeerLatency,
		"Most recently measured peer round-trip latency in seconds.", "peer"); err != nil {
		return err
	}
	if m.PeerScore, err = registry.Gauge(MetricPeerScore,
		"Most recent scoring-engine total score for a peer (lower is better).", "peer"); err != nil {
		return err
	}
	if m.PeerEligible, err = registry.Gauge(MetricPeerEligible,
		"Whether a peer was eligible in the most recent scoring pass (1 eligible, 0 not).",
		"peer"); err != nil {
		return err
	}
	if m.PeersKnown, err = registry.Gauge(MetricPeersKnown,
		"Number of peers currently known to the local agent."); err != nil {
		return err
	}
	if m.AgentReady, err = registry.Gauge(MetricAgentReady,
		"Whether the local agent reports ready (1 ready, 0 not ready).", "node"); err != nil {
		return err
	}
	if m.PeerScrapeFailures, err = registry.Counter(MetricPeerScrapeFailures,
		"Failed telemetry scrapes of a remote peer.", "peer"); err != nil {
		return err
	}
	if m.TelemetryCollect, err = registry.Counter(MetricTelemetryCollectErr,
		"Failed local node telemetry collections."); err != nil {
		return err
	}
	return nil
}

// Handler serves the scrape endpoint.
func (m *WayfinderMetrics) Handler() http.Handler {
	if m == nil {
		return http.NotFoundHandler()
	}
	return m.Registry.Handler()
}

// RecordSelection records a successful peer selection and refreshes the peer
// gauges from the same scoring pass so scrape data matches the decision.
func (m *WayfinderMetrics) RecordSelection(peer, strategy string, candidates []PeerScoreSample) {
	if m == nil {
		return
	}
	m.PeerSelections.Inc(peer, strategy)
	for _, candidate := range candidates {
		m.PeerScore.Set(candidate.Score, candidate.PeerID)
		if candidate.Eligible {
			m.PeerEligible.Set(1, candidate.PeerID)
		} else {
			m.PeerEligible.Set(0, candidate.PeerID)
		}
	}
}

// RecordRegistryFallback records an explicit fallback decision.
func (m *WayfinderMetrics) RecordRegistryFallback(reason string) {
	if m == nil {
		return
	}
	m.RegistryFallbacks.Inc()
	if reason != "" {
		m.SelectionFailures.Inc(reason)
	}
}

// RecordSelectionFailure records a request that could not produce a decision.
func (m *WayfinderMetrics) RecordSelectionFailure(reason string) {
	if m == nil {
		return
	}
	if reason == "" {
		reason = "unknown"
	}
	m.SelectionFailures.Inc(reason)
}

// RecordPeerLatency records a measured peer round trip.
func (m *WayfinderMetrics) RecordPeerLatency(peer string, rtt time.Duration) {
	if m == nil {
		return
	}
	m.PeerLatency.Set(rtt.Seconds(), peer)
}

// RecordTransferAttempt records one measured transfer attempt result.
func (m *WayfinderMetrics) RecordTransferAttempt(peer, strategy string, duration time.Duration, bytes int64, success bool, reason string) {
	if m == nil {
		return
	}
	if success {
		m.TransferDuration.Observe(duration.Seconds(), peer, strategy)
		m.TransferBytes.Add(float64(bytes), peer, strategy)
		return
	}
	if reason == "" {
		reason = "unknown"
	}
	m.TransferFailures.Inc(peer, reason)
}

// RecordFallback records that a request needed a second attempt.
func (m *WayfinderMetrics) RecordFallback(strategy string) {
	if m == nil {
		return
	}
	m.Fallbacks.Inc(strategy)
}

// SetPeersKnown publishes the current peer-table size.
func (m *WayfinderMetrics) SetPeersKnown(count int) {
	if m == nil {
		return
	}
	m.PeersKnown.Set(float64(count))
}

// SetAgentReady publishes local readiness.
func (m *WayfinderMetrics) SetAgentReady(node string, ready bool) {
	if m == nil {
		return
	}
	if ready {
		m.AgentReady.Set(1, node)
		return
	}
	m.AgentReady.Set(0, node)
}

// RecordPeerScrapeFailure records a failed remote telemetry scrape.
func (m *WayfinderMetrics) RecordPeerScrapeFailure(peer string) {
	if m == nil {
		return
	}
	m.PeerScrapeFailures.Inc(peer)
}

// RecordTelemetryCollectionFailure records a failed local telemetry sample.
func (m *WayfinderMetrics) RecordTelemetryCollectionFailure() {
	if m == nil {
		return
	}
	m.TelemetryCollect.Inc()
}

// PeerScoreSample is the minimal scoring detail the metrics layer needs. It
// keeps this package independent of the models package.
type PeerScoreSample struct {
	PeerID   string
	Score    float64
	Eligible bool
}
