package bench

import (
	"time"

	"wayfinder/internal/models"
	"wayfinder/internal/observability"
)

// PeerProfile records the profile assigned to one peer so a result file is
// auditable without rerunning the benchmark. Every field that the scoring
// engine reads is present, so a scenario's peer equality can be verified from
// the result file itself.
type PeerProfile struct {
	PeerID            string          `json:"peer_id"`
	ResponseDelayMs   float64         `json:"response_delay_ms"`
	CPUPercent        float64         `json:"cpu_percent"`
	MemoryPercent     float64         `json:"memory_percent"`
	PacketLossPercent float64         `json:"packet_loss_percent"`
	BandwidthBytes    int64           `json:"bandwidth_limit_bytes_per_second"`
	MaxConcurrent     int             `json:"max_concurrent_transfers"`
	Locality          models.Locality `json:"locality"`
	Healthy           bool            `json:"healthy"`
	HasImage          bool            `json:"has_image"`
}

// ScenarioResult holds every measured number for one scenario.
type ScenarioResult struct {
	Name            string        `json:"name"`
	Description     string        `json:"description"`
	ConditionKind   ConditionKind `json:"condition_kind"`
	ConditionSource string        `json:"condition_source"`
	Executed        bool          `json:"executed"`
	SkipReason      string        `json:"skip_reason,omitempty"`
	// AffectedPeer is the peer the condition was applied to, if any.
	AffectedPeer string        `json:"affected_peer,omitempty"`
	Profiles     []PeerProfile `json:"peer_profiles"`

	Strategies []StrategyResult `json:"strategies"`
}

// StrategyResult is the measured outcome of one selection strategy inside one
// scenario. Every field is computed from real transfer records.
type StrategyResult struct {
	Strategy string `json:"strategy"`

	Requests            int `json:"requests"`
	SuccessfulTransfers int `json:"successful_transfers"`
	FailedTransfers     int `json:"failed_transfers"`
	// FailedAttempts counts individual HTTP attempts that failed, which is
	// larger than failed transfers when a fallback succeeded.
	FailedAttempts    int   `json:"failed_attempts"`
	TotalAttempts     int   `json:"total_attempts"`
	FallbackCount     int   `json:"fallback_count"`
	RegistryFallbacks int   `json:"registry_fallbacks"`
	BytesTransferred  int64 `json:"bytes_transferred"`

	AverageTransferMs float64 `json:"average_transfer_ms"`
	MedianTransferMs  float64 `json:"median_transfer_ms"`
	P95TransferMs     float64 `json:"p95_transfer_ms"`
	MinTransferMs     float64 `json:"min_transfer_ms"`
	MaxTransferMs     float64 `json:"max_transfer_ms"`
	AverageAttemptMs  float64 `json:"average_attempt_ms"`

	// Rates are fractions in [0,1] and are 0 when the denominator is 0.
	FailureRate          float64 `json:"failure_rate"`
	FallbackRate         float64 `json:"fallback_rate"`
	RegistryFallbackRate float64 `json:"registry_fallback_rate"`

	SelectedPeerCount map[string]int `json:"selected_peer_count"`
	// SelectionShare is the fraction of successful requests per peer.
	SelectionShare map[string]float64 `json:"selection_share"`

	// MetricsSnapshot is the Prometheus exposition produced while this
	// strategy ran, so benchmark runs can be correlated with /metrics.
	MetricsSnapshot string `json:"prometheus_metrics_snapshot,omitempty"`
}

// Summary aggregates the whole run.
type Summary struct {
	Scenarios              int   `json:"scenarios"`
	ExecutedScenarios      int   `json:"executed_scenarios"`
	SkippedScenarios       int   `json:"skipped_scenarios"`
	Strategies             int   `json:"strategies"`
	TotalRequests          int   `json:"total_requests"`
	TotalTransfers         int   `json:"total_transfers"`
	TotalFailedTransfers   int   `json:"total_failed_transfers"`
	TotalFallbacks         int   `json:"total_fallbacks"`
	TotalRegistryFallbacks int   `json:"total_registry_fallbacks"`
	TotalBytes             int64 `json:"total_bytes_transferred"`
	// ObservedDifferences counts scenarios where at least one measured metric
	// differs between the compared strategies. It is an observation, not a
	// claim about which strategy is better.
	ObservedDifferences int `json:"scenarios_with_measured_differences"`
}

// Report is the machine-readable benchmark result written to
// results/benchmark.json.
type Report struct {
	ExperimentID   string           `json:"experiment_id"`
	GeneratedAt    time.Time        `json:"generated_at"`
	ImageFile      string           `json:"image_file"`
	ImageSizeBytes int64            `json:"image_size_bytes"`
	ImageSHA256    string           `json:"image_sha256"`
	ConfigPath     string           `json:"config_path"`
	Config         Config           `json:"config"`
	Environment    Environment      `json:"environment"`
	Scenarios      []ScenarioResult `json:"scenarios"`
	Summary        Summary          `json:"summary"`
	// Records holds one entry per measured request, including the selection
	// evidence captured from the executor's DecisionObserver, so the JSON
	// report is self-contained and lines up with the CSV row for row.
	Records []DecisionRecord `json:"records"`
	// Metrics lists the metric names the benchmark records, so the JSON is
	// self-describing for the dashboard and the documentation.
	Metrics []string `json:"prometheus_metrics"`
}

// Environment captures the machine the measurements came from. Benchmark
// numbers are only comparable within an identical environment block.
type Environment struct {
	OS        string `json:"os"`
	Arch      string `json:"arch"`
	GoVersion string `json:"go_version"`
	NumCPU    int    `json:"num_cpu"`
	Hostname  string `json:"hostname"`
	// NetworkMode records how packet loss was produced, so "simulated" is
	// visible in the result file itself.
	NetworkMode string `json:"network_mode"`
	// LoopbackOnly is true because all experiment peers bind 127.0.0.1.
	LoopbackOnly bool `json:"loopback_only"`
}

// documentedMetrics mirrors internal/observability so the report can name the
// metrics it populates.
var documentedMetrics = []string{
	observability.MetricPeerSelections,
	observability.MetricRegistryFallbacks,
	observability.MetricTransferDuration,
	observability.MetricTransferFailures,
	observability.MetricTransferBytes,
	observability.MetricFallbacks,
	observability.MetricPeerLatency,
	observability.MetricPeerScore,
	observability.MetricPeersKnown,
}

// DecisionRecord is one CSV row: a single measured request.
type DecisionRecord struct {
	Timestamp           time.Time     `json:"timestamp"`
	ExperimentID        string        `json:"experiment_id"`
	Scenario            string        `json:"scenario"`
	ConditionKind       ConditionKind `json:"condition_kind"`
	Strategy            string        `json:"strategy"`
	RequestID           string        `json:"request_id"`
	Image               string        `json:"image"`
	ImageSizeBytes      int64         `json:"image_size_bytes"`
	ImageSHA256         string        `json:"image_sha256"`
	Requests            int           `json:"requests"`
	Concurrency         int           `json:"concurrency"`
	SelectedPeer        string        `json:"selected_peer"`
	SelectedScore       float64       `json:"selected_score"`
	SelectionReason     string        `json:"selection_reason,omitempty"`
	CandidateScoresJSON string        `json:"candidate_scores_json,omitempty"`
	Fallback            bool          `json:"fallback"`
	RegistryFallback    bool          `json:"registry_fallback"`
	Success             bool          `json:"success"`
	DurationMs          float64       `json:"duration_ms"`
	BytesTransferred    int64         `json:"bytes_transferred"`
	Attempts            int           `json:"attempts"`
	FailedAttempts      int           `json:"failed_attempts"`
	FailureReason       string        `json:"failure_reason,omitempty"`
	Peer                string        `json:"attempt_peer,omitempty"`
	AttemptDurationMs   float64       `json:"attempt_duration_ms"`
	AttemptSuccess      bool          `json:"attempt_success"`
}
