// Package bench implements the Phase 5 controlled benchmark: a scenario matrix
// that runs identical workloads through baseline and Wayfinder peer selection
// and reports the measured results.
//
// It deliberately reuses the Phase 3/4 transfer layer (internal/transfer) and
// the existing scoring engine. The only difference between the compared modes
// is the selection strategy passed to transfer.Executor; no scoring logic is
// duplicated or altered here.
package bench

import (
	"time"

	"wayfinder/internal/transfer"
)

// Scenario names. These are the controlled conditions required by the
// benchmark; each maps to a documented condition type so a reader always knows
// whether a value was simulated, application-level controlled, or measured.
const (
	ScenarioEqualPeers     = "equal-peers"
	ScenarioLatencySkew    = "latency-skew"
	ScenarioBandwidthSkew  = "bandwidth-skew"
	ScenarioOverloadedPeer = "overloaded-peer"
	ScenarioPacketLoss     = "packet-loss"
	ScenarioPeerFailure    = "peer-failure"
	ScenarioRecovery       = "recovery"
)

// ConditionKind classifies how a scenario's condition was produced. It is
// written into the result files so simulated values are never presented as
// environment measurements.
type ConditionKind string

const (
	// ConditionNone means the scenario needs no perturbation (equal peers).
	ConditionNone ConditionKind = "none"
	// ConditionSimulated means a value was fed to the scoring engine without
	// changing the system under test. No packets are dropped and no CPU is
	// consumed on the peer.
	ConditionSimulated ConditionKind = "simulated"
	// ConditionApplicationLevel means the local HTTP peer server was
	// configured to delay responses, rate-limit bytes, or refuse requests.
	// Transfers are really affected and really measured.
	ConditionApplicationLevel ConditionKind = "application-level-controlled"
	// ConditionMeasured means the value was read back from the running system.
	ConditionMeasured ConditionKind = "measured"
	// ConditionTCNetem means real kernel-level network impairment.
	ConditionTCNetem ConditionKind = "tc-netem"
	// ConditionNotExecuted means the scenario could not run in this
	// environment and no measurement was produced.
	ConditionNotExecuted ConditionKind = "not-executed"
)

// Config controls one benchmark run.
type Config struct {
	ExperimentID string
	ImageFile    string
	ConfigPath   string
	OutputJSON   string
	OutputCSV    string
	OutputDir    string

	PeerCount   int
	Requests    int
	Concurrency int
	Seed        int64

	RequestTimeout time.Duration
	// SettleDelay is applied after a condition is established and after it is
	// restored, so telemetry reflects the new state before measurements start.
	SettleDelay time.Duration

	// Strategies to compare. Empty means baseline-first and wayfinder.
	Strategies []transfer.Strategy

	// Scenario selection. Empty means every scenario in the documented order.
	Scenarios []string

	// Peer profiles.
	BaselineLatency   time.Duration
	LatencyStep       time.Duration
	BaselineCPU       float64
	BaselineMemory    float64
	OverloadedCPU     float64
	OverloadedMemory  float64
	MaxConcurrent     int
	OverloadedMaxConc int

	// Scenario magnitudes. DegradedPeer defaults to peer A because it is the
	// peer both strategies would otherwise prefer (lowest latency and load),
	// so a condition applied to it is actually observable. Degrading a peer
	// that already loses would make most scenarios a no-op.
	DegradedLatency    time.Duration
	DegradedPacketLoss float64
	DegradedBandwidth  int64
	DegradedPeer       int
	OverloadedPeer     int
	FailurePeer        int
	CPULoadWorkers     int

	// NetworkMode is "simulated" (default) or "tc-netem". tc-netem is never
	// applied automatically: the packet-loss scenario is recorded as not
	// executed so no host configuration is changed without an explicit action.
	NetworkMode string
}

// DefaultConfig returns small, reproducible defaults.
func DefaultConfig() Config {
	return Config{
		ExperimentID:       "benchmark-local",
		PeerCount:          3,
		Requests:           10,
		Concurrency:        2,
		Seed:               1,
		RequestTimeout:     60 * time.Second,
		SettleDelay:        150 * time.Millisecond,
		Strategies:         []transfer.Strategy{transfer.BaselineFirst, transfer.Wayfinder},
		BaselineLatency:    2 * time.Millisecond,
		LatencyStep:        6 * time.Millisecond,
		BaselineCPU:        15,
		BaselineMemory:     20,
		OverloadedCPU:      85,
		OverloadedMemory:   80,
		MaxConcurrent:      4,
		OverloadedMaxConc:  1,
		DegradedLatency:    80 * time.Millisecond,
		DegradedPacketLoss: 10,
		DegradedBandwidth:  512 * 1024,
		DegradedPeer:       0,
		OverloadedPeer:     0,
		FailurePeer:        0,
		CPULoadWorkers:     1,
		NetworkMode:        "simulated",
	}
}

// AllScenarios is the documented execution order.
func AllScenarios() []string {
	return []string{
		ScenarioEqualPeers,
		ScenarioLatencySkew,
		ScenarioBandwidthSkew,
		ScenarioOverloadedPeer,
		ScenarioPacketLoss,
		ScenarioPeerFailure,
		ScenarioRecovery,
	}
}

// scenarioSpec is the static description of one benchmark scenario.
type scenarioSpec struct {
	Name          string
	Description   string
	Kind          ConditionKind
	ConditionType transfer.DynamicConditionType
	Source        string
	// AffectsSelection notes whether the condition changes any current scoring
	// factor. It is descriptive metadata, not a claim about the outcome.
	AffectsSelection bool
}

var scenarioSpecs = map[string]scenarioSpec{
	ScenarioEqualPeers: {
		Name:             ScenarioEqualPeers,
		Description:      "Every peer has identical latency, bandwidth, load, packet loss, locality, capacity, health, and image availability, so no scoring factor distinguishes them.",
		Kind:             ConditionNone,
		ConditionType:    transfer.ConditionInitial,
		Source:           "identical_configured_profiles_plus_measured_rtt",
		AffectsSelection: false,
	},
	ScenarioLatencySkew: {
		Name:             ScenarioLatencySkew,
		Description:      "One peer adds a response delay; the resulting RTT is measured by probe.",
		Kind:             ConditionApplicationLevel,
		ConditionType:    transfer.ConditionServerLatency,
		Source:           "server_response_delay_measured_by_rtt_probe",
		AffectsSelection: true,
	},
	ScenarioBandwidthSkew: {
		Name:             ScenarioBandwidthSkew,
		Description:      "One peer is rate-limited by its HTTP server. Bandwidth is not a scoring factor.",
		Kind:             ConditionApplicationLevel,
		ConditionType:    transfer.ConditionServerBandwidth,
		Source:           "server_rate_limiter",
		AffectsSelection: false,
	},
	ScenarioOverloadedPeer: {
		Name:             ScenarioOverloadedPeer,
		Description:      "One peer has reduced capacity and a high load input.",
		Kind:             ConditionApplicationLevel,
		ConditionType:    transfer.ConditionLocalCPU,
		Source:           "reduced_server_capacity_plus_configured_load_input",
		AffectsSelection: true,
	},
	ScenarioPacketLoss: {
		Name:             ScenarioPacketLoss,
		Description:      "A packet-loss value is fed to the scoring engine only. No packets are dropped.",
		Kind:             ConditionSimulated,
		ConditionType:    transfer.ConditionSimulatedPacket,
		Source:           "simulated_scorer_input",
		AffectsSelection: true,
	},
	ScenarioPeerFailure: {
		Name:             ScenarioPeerFailure,
		Description:      "One peer's HTTP server is switched to unhealthy, so probes really return 503.",
		Kind:             ConditionApplicationLevel,
		ConditionType:    transfer.ConditionMeasuredFailure,
		Source:           "http_server_health_state",
		AffectsSelection: true,
	},
	ScenarioRecovery: {
		Name:             ScenarioRecovery,
		Description:      "Every peer is returned to its baseline profile before measurement.",
		Kind:             ConditionApplicationLevel,
		ConditionType:    transfer.ConditionRecovery,
		Source:           "restored_conditions_plus_measured_http",
		AffectsSelection: false,
	},
}
