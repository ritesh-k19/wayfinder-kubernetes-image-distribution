package transfer

import (
	"time"

	"wayfinder/internal/models"
)

// DynamicConditionType makes the provenance of an experimental condition
// explicit. It is intentionally not inferred from the result.
type DynamicConditionType string

const (
	ConditionInitial         DynamicConditionType = "initial"
	ConditionMeasuredFailure DynamicConditionType = "measured_http_failure"
	ConditionServerLatency   DynamicConditionType = "server_response_delay"
	ConditionSimulatedPacket DynamicConditionType = "simulated_scorer_input"
	ConditionServerBandwidth DynamicConditionType = "server_rate_limiter"
	ConditionLocalCPU        DynamicConditionType = "local_cpu_burner_plus_simulated_input"
	ConditionRecovery        DynamicConditionType = "restored_condition"
	ConditionBaseline        DynamicConditionType = "baseline_measurement"
)

// DynamicExperimentConfig configures a reproducible multi-phase experiment.
type DynamicExperimentConfig struct {
	ExperimentID        string
	ImageFile           string
	ConfigPath          string
	OutputJSON          string
	OutputCSV           string
	PeerCount           int
	RequestsPerScenario int
	Concurrency         int
	TelemetryInterval   time.Duration
	ScenarioDuration    time.Duration
	RequestTimeout      time.Duration
	Seed                int64
	NetworkMode         string

	// The initial profiles implement the requested starting conditions:
	// peer A low latency + low load, peer B medium latency + medium load,
	// peer C high latency + low load.
	InitialLatencyBase   time.Duration
	InitialLatencyStep   time.Duration
	InitialCPUPercent    float64
	InitialMemoryPercent float64
	MediumCPUPercent     float64
	MediumMemoryPercent  float64

	DegradedLatency       time.Duration
	DegradedPacketLoss    float64
	DegradedBandwidth     int64
	DegradedCPUPercent    float64
	DegradedMemoryPercent float64
	CPULoadWorkers        int
}

// DynamicPeerTelemetry records the values available to the scorer plus the
// provenance of each value. A simulated value is never presented as measured.
type DynamicPeerTelemetry struct {
	PeerID                       string              `json:"peer_id"`
	Health                       models.HealthStatus `json:"health"`
	Ready                        bool                `json:"ready"`
	Locality                     models.Locality     `json:"locality"`
	LatencyMs                    float64             `json:"latency_ms"`
	LatencySource                string              `json:"latency_source"`
	CPUPercent                   float64             `json:"cpu_percent"`
	CPUSource                    string              `json:"cpu_source"`
	MemoryPercent                float64             `json:"memory_percent"`
	MemorySource                 string              `json:"memory_source"`
	PacketLossPercent            float64             `json:"packet_loss_percent"`
	PacketLossSource             string              `json:"packet_loss_source"`
	ActiveTransfers              int                 `json:"active_transfers"`
	ActiveTransfersSource        string              `json:"active_transfers_source"`
	BandwidthLimitBytesPerSecond int64               `json:"bandwidth_limit_bytes_per_second,omitempty"`
	BandwidthSource              string              `json:"bandwidth_source"`
	ServerHealthError            string              `json:"server_health_error,omitempty"`
}

// DynamicPeerScore is a flattened existing scoring-engine breakdown.
type DynamicPeerScore struct {
	PeerID               string  `json:"peer_id"`
	Eligible             bool    `json:"eligible"`
	IneligibilityReason  string  `json:"ineligibility_reason,omitempty"`
	TotalScore           float64 `json:"total_score"`
	NormalizedLatency    float64 `json:"normalized_latency"`
	NormalizedLoad       float64 `json:"normalized_load"`
	NormalizedTransfers  float64 `json:"normalized_transfers"`
	NormalizedPacketLoss float64 `json:"normalized_packet_loss"`
	NormalizedLocality   float64 `json:"normalized_locality"`
	WeightedLatency      float64 `json:"weighted_latency"`
	WeightedLoad         float64 `json:"weighted_load"`
	WeightedTransfers    float64 `json:"weighted_transfers"`
	WeightedPacketLoss   float64 `json:"weighted_packet_loss"`
	WeightedLocality     float64 `json:"weighted_locality"`
	HealthPenalty        float64 `json:"health_penalty"`
}

// DynamicCondition records an applied or restored condition and its time.
type DynamicCondition struct {
	Name          string               `json:"name"`
	Type          DynamicConditionType `json:"type"`
	PeerID        string               `json:"peer_id,omitempty"`
	AppliedAt     time.Time            `json:"applied_at,omitempty"`
	RestoredAt    time.Time            `json:"restored_at,omitempty"`
	Parameters    map[string]any       `json:"parameters,omitempty"`
	Source        string               `json:"source"`
	Executed      bool                 `json:"executed"`
	ExecutionNote string               `json:"execution_note,omitempty"`
}

// DynamicDecisionRecord is the auditable unit of the experiment. It combines
// the exact selection decision with the measured HTTP transfer.
type DynamicDecisionRecord struct {
	Timestamp          time.Time              `json:"timestamp"`
	ExperimentID       string                 `json:"experiment_id"`
	Scenario           string                 `json:"scenario"`
	ConditionType      DynamicConditionType   `json:"condition_type"`
	SelectionMethod    Strategy               `json:"selection_method"`
	RequestID          string                 `json:"request_id"`
	Image              string                 `json:"image"`
	ImageSizeBytes     int64                  `json:"image_size_bytes"`
	ImageSHA256        string                 `json:"image_sha256"`
	PeerScores         []DynamicPeerScore     `json:"peer_scores"`
	Telemetry          []DynamicPeerTelemetry `json:"telemetry"`
	SelectedPeer       string                 `json:"selected_peer,omitempty"`
	SelectionReason    string                 `json:"selection_reason"`
	Fallback           bool                   `json:"fallback"`
	RegistryFallback   bool                   `json:"registry_fallback"`
	DetectionLatencyMs float64                `json:"detection_latency_ms"`
	Transfer           ExecutionRecord        `json:"transfer"`
}

// DynamicScenarioReport summarizes one phase of the experiment.
type DynamicScenarioReport struct {
	Name          string               `json:"name"`
	ConditionType DynamicConditionType `json:"condition_type"`
	StartedAt     time.Time            `json:"started_at"`
	EndedAt       time.Time            `json:"ended_at"`
	DecisionCount int                  `json:"decision_count"`
	Transfer      TransferSummary      `json:"transfer_summary"`
	SelectedPeers map[string]int       `json:"selected_peers"`
}

// DynamicExperimentSummary is the overall machine-readable summary.
type DynamicExperimentSummary struct {
	Decisions              int            `json:"decisions"`
	TransferAttempts       int            `json:"transfer_attempts"`
	TransferFailures       int            `json:"transfer_failures"`
	BytesTransferred       int64          `json:"bytes_transferred"`
	FallbackCount          int            `json:"fallback_count"`
	RegistryFallbackCount  int            `json:"registry_fallback_count"`
	PeerSelectionCount     map[string]int `json:"peer_selection_count"`
	ScenarioCount          int            `json:"scenario_count"`
	ConditionChangeCount   int            `json:"condition_change_count"`
	ObservedSelectionShift int            `json:"observed_selection_shift"`
}

// DynamicExperimentReport is written to results/dynamic-experiment.json.
type DynamicExperimentReport struct {
	ExperimentID   string                   `json:"experiment_id"`
	GeneratedAt    time.Time                `json:"generated_at"`
	ImageFile      string                   `json:"image_file"`
	ImageSizeBytes int64                    `json:"image_size_bytes"`
	ImageSHA256    string                   `json:"image_sha256"`
	Config         DynamicExperimentConfig  `json:"config"`
	Conditions     []DynamicCondition       `json:"conditions"`
	Scenarios      []DynamicScenarioReport  `json:"scenarios"`
	Records        []DynamicDecisionRecord  `json:"records"`
	Summary        DynamicExperimentSummary `json:"summary"`
}
