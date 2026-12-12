package transfer

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"

	"wayfinder/internal/config"
	"wayfinder/internal/models"
	"wayfinder/internal/scoring"
)

// DefaultDynamicExperimentConfig returns small, reproducible defaults for a
// local three-peer run.
func DefaultDynamicExperimentConfig() DynamicExperimentConfig {
	return DynamicExperimentConfig{
		ExperimentID:          "dynamic-local",
		PeerCount:             3,
		RequestsPerScenario:   3,
		Concurrency:           2,
		TelemetryInterval:     100 * time.Millisecond,
		ScenarioDuration:      200 * time.Millisecond,
		RequestTimeout:        30 * time.Second,
		Seed:                  1,
		NetworkMode:           "simulated",
		InitialLatencyBase:    2 * time.Millisecond,
		InitialLatencyStep:    8 * time.Millisecond,
		InitialCPUPercent:     12,
		InitialMemoryPercent:  18,
		MediumCPUPercent:      45,
		MediumMemoryPercent:   55,
		DegradedLatency:       120 * time.Millisecond,
		DegradedPacketLoss:    15,
		DegradedBandwidth:     2 * 1024 * 1024,
		DegradedCPUPercent:    90,
		DegradedMemoryPercent: 85,
		CPULoadWorkers:        2,
	}
}

type dynamicPeer struct {
	peer           *Peer
	server         *Server
	initialDelay   time.Duration
	initialCPU     float64
	initialMemory  float64
	bandwidthLimit int64
	lastProbeError string
}

type dynamicRunner struct {
	cfg            DynamicExperimentConfig
	engine         *scoring.Engine
	imageName      string
	imageSize      int64
	imageSHA       string
	clientLocality models.Locality
	peers          []*dynamicPeer
}

type dynamicTrace struct {
	timestamp time.Time
	scores    []DynamicPeerScore
	telemetry []DynamicPeerTelemetry
	decision  models.SelectionResult
}

// RunDynamicExperiment runs the complete Phase 4 sequence. It performs real
// HTTP transfers for every decision; conditions are labeled as measured,
// server-injected, or simulated in the report.
func RunDynamicExperiment(ctx context.Context, cfg DynamicExperimentConfig) (DynamicExperimentReport, error) {
	if cfg.NetworkMode == "" {
		cfg.NetworkMode = "simulated"
	}
	if err := validateDynamicConfig(cfg); err != nil {
		return DynamicExperimentReport{}, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if cfg.ExperimentID == "" {
		cfg.ExperimentID = "dynamic-" + time.Now().UTC().Format("20060102T150405Z")
	}
	if cfg.OutputJSON == "" {
		cfg.OutputJSON = filepath.Join("results", "dynamic-experiment.json")
	}
	if cfg.OutputCSV == "" {
		cfg.OutputCSV = filepath.Join("results", "dynamic-experiment.csv")
	}

	scoringConfig := config.DefaultConfig()
	if cfg.ConfigPath != "" {
		loaded, err := config.LoadConfig(cfg.ConfigPath)
		if err != nil {
			return DynamicExperimentReport{}, err
		}
		scoringConfig = *loaded
	}

	runner, err := newDynamicRunner(cfg, scoringConfig)
	if err != nil {
		return DynamicExperimentReport{}, err
	}
	defer runner.close()

	report := DynamicExperimentReport{
		ExperimentID:   cfg.ExperimentID,
		GeneratedAt:    time.Now().UTC(),
		ImageFile:      cfg.ImageFile,
		ImageSizeBytes: runner.imageSize,
		ImageSHA256:    runner.imageSHA,
		Config:         cfg,
		Conditions:     make([]DynamicCondition, 0),
		Scenarios:      make([]DynamicScenarioReport, 0),
		Records:        make([]DynamicDecisionRecord, 0),
	}

	runner.refreshTelemetry(ctx)
	report.Conditions = append(report.Conditions, DynamicCondition{
		Name:       "initial",
		Type:       ConditionInitial,
		AppliedAt:  time.Now().UTC(),
		Parameters: map[string]any{"peer_count": cfg.PeerCount, "image": runner.imageName},
		Source:     "configured_initial_conditions_plus_measured_http_rtt",
		Executed:   true,
	})

	initialRecords, initialSummary := runner.runPhase(ctx, "initial", ConditionInitial, Wayfinder, time.Time{})
	report.Records = append(report.Records, initialRecords...)
	report.Scenarios = append(report.Scenarios, runner.scenarioReport("initial", ConditionInitial, initialRecords, initialSummary))

	// Baseline measurements are recorded separately so the dynamic Wayfinder
	// sequence is comparable with simple first/random selection.
	baselineFirst, baselineFirstSummary := runner.runPhase(ctx, "initial-baseline-first", ConditionBaseline, BaselineFirst, time.Time{})
	report.Records = append(report.Records, baselineFirst...)
	report.Scenarios = append(report.Scenarios, runner.scenarioReport("initial-baseline-first", ConditionBaseline, baselineFirst, baselineFirstSummary))
	baselineRandom, baselineRandomSummary := runner.runPhase(ctx, "initial-baseline-random", ConditionBaseline, BaselineRandom, time.Time{})
	report.Records = append(report.Records, baselineRandom...)
	report.Scenarios = append(report.Scenarios, runner.scenarioReport("initial-baseline-random", ConditionBaseline, baselineRandom, baselineRandomSummary))

	target := ""
	if len(initialRecords) > 0 {
		target = initialRecords[0].SelectedPeer
	}
	if target == "" {
		// Do not fabricate a target when the measured initial run had no
		// eligible peer. The remaining phases still record their conditions
		// as not executed.
		report.Conditions = append(report.Conditions, DynamicCondition{
			Name: "no-initial-target", Type: ConditionInitial, Source: "measured_initial_decision", Executed: false,
			ExecutionNote: "initial run did not select a peer",
		})
	}

	// 1. Selected peer failure.
	appliedAt := time.Now().UTC()
	condition := DynamicCondition{Name: "selected-peer-failure", Type: ConditionMeasuredFailure, PeerID: target, AppliedAt: appliedAt, Source: "http_server_health_state", Executed: target != ""}
	if target != "" {
		if targetPeer := runner.findPeer(target); targetPeer != nil {
			targetPeer.server.SetHealthy(false)
			condition.Parameters = map[string]any{"health": "unhealthy"}
		}
	} else {
		condition.ExecutionNote = "no selected peer to make unavailable"
	}
	report.Conditions = append(report.Conditions, condition)
	runner.waitScenario(ctx)
	runner.refreshTelemetry(ctx)
	failureRecords, failureSummary := runner.runPhase(ctx, "selected-peer-failure", ConditionMeasuredFailure, Wayfinder, appliedAt)
	report.Records = append(report.Records, failureRecords...)
	report.Scenarios = append(report.Scenarios, runner.scenarioReport("selected-peer-failure", ConditionMeasuredFailure, failureRecords, failureSummary))
	if targetPeer := runner.findPeer(target); targetPeer != nil {
		targetPeer.server.SetHealthy(true)
		condition.RestoredAt = time.Now().UTC()
		report.Conditions[len(report.Conditions)-1] = condition
	}

	// 2. Latency degradation. The peer server adds a controlled response
	// delay and the RTT probe measures the result, so the latency input to
	// the scorer is a real measurement of an artificial condition.
	appliedAt = time.Now().UTC()
	condition = DynamicCondition{Name: "latency-degradation", Type: ConditionServerLatency, PeerID: target, AppliedAt: appliedAt, Source: "server_response_delay_measured_by_rtt_probe", Executed: target != ""}
	if targetPeer := runner.findPeer(target); targetPeer != nil {
		targetPeer.server.SetResponseDelay(targetPeer.initialDelay + cfg.DegradedLatency)
		condition.Parameters = map[string]any{
			"added_response_delay_ms": float64(cfg.DegradedLatency.Microseconds()) / 1000.0,
		}
	} else {
		condition.ExecutionNote = "no selected peer to delay"
	}
	report.Conditions = append(report.Conditions, condition)
	runner.waitScenario(ctx)
	runner.refreshTelemetry(ctx)
	latencyRecords, latencySummary := runner.runPhase(ctx, "latency-degradation", ConditionServerLatency, Wayfinder, appliedAt)
	report.Records = append(report.Records, latencyRecords...)
	report.Scenarios = append(report.Scenarios, runner.scenarioReport("latency-degradation", ConditionServerLatency, latencyRecords, latencySummary))
	if targetPeer := runner.findPeer(target); targetPeer != nil {
		targetPeer.server.SetResponseDelay(targetPeer.initialDelay)
		condition.RestoredAt = time.Now().UTC()
		report.Conditions[len(report.Conditions)-1] = condition
	}

	// 3. High packet loss. The default runner uses a clearly labeled simulated
	// scorer input. It never applies tc/netem silently.
	appliedAt = time.Now().UTC()
	condition = DynamicCondition{Name: "high-packet-loss", Type: ConditionSimulatedPacket, PeerID: target, AppliedAt: appliedAt, Source: "simulated_scorer_input", Executed: target != "" && cfg.NetworkMode != "tc-netem"}
	if condition.Executed {
		if targetPeer := runner.findPeer(target); targetPeer != nil {
			targetPeer.peer.PacketLossPercent = cfg.DegradedPacketLoss
			condition.Parameters = map[string]any{"packet_loss_percent": cfg.DegradedPacketLoss}
		}
	} else if cfg.NetworkMode == "tc-netem" {
		condition.ExecutionNote = "tc/netem mode requested; no automatic impairment was applied. Use the documented explicit tc script and rerun."
	} else {
		condition.ExecutionNote = "no selected peer to modify"
	}
	report.Conditions = append(report.Conditions, condition)
	runner.waitScenario(ctx)
	runner.refreshTelemetry(ctx)
	packetRecords, packetSummary := runner.runPhase(ctx, "high-packet-loss", ConditionSimulatedPacket, Wayfinder, appliedAt)
	report.Records = append(report.Records, packetRecords...)
	report.Scenarios = append(report.Scenarios, runner.scenarioReport("high-packet-loss", ConditionSimulatedPacket, packetRecords, packetSummary))
	if targetPeer := runner.findPeer(target); targetPeer != nil {
		targetPeer.peer.PacketLossPercent = 0
		condition.RestoredAt = time.Now().UTC()
		report.Conditions[len(report.Conditions)-1] = condition
	}

	// 4. Bandwidth degradation is an actual server-side rate-limit condition;
	// transfer duration and bytes are measured from the HTTP body transfer.
	appliedAt = time.Now().UTC()
	condition = DynamicCondition{Name: "bandwidth-degradation", Type: ConditionServerBandwidth, PeerID: target, AppliedAt: appliedAt, Source: "server_rate_limiter", Executed: target != ""}
	if targetPeer := runner.findPeer(target); targetPeer != nil {
		targetPeer.server.SetBandwidthBytesPerSecond(cfg.DegradedBandwidth)
		targetPeer.bandwidthLimit = cfg.DegradedBandwidth
		condition.Parameters = map[string]any{"bandwidth_bytes_per_second": cfg.DegradedBandwidth}
	} else {
		condition.ExecutionNote = "no selected peer to limit"
	}
	report.Conditions = append(report.Conditions, condition)
	runner.waitScenario(ctx)
	runner.refreshTelemetry(ctx)
	bandwidthRecords, bandwidthSummary := runner.runPhase(ctx, "bandwidth-degradation", ConditionServerBandwidth, Wayfinder, appliedAt)
	report.Records = append(report.Records, bandwidthRecords...)
	report.Scenarios = append(report.Scenarios, runner.scenarioReport("bandwidth-degradation", ConditionServerBandwidth, bandwidthRecords, bandwidthSummary))
	if targetPeer := runner.findPeer(target); targetPeer != nil {
		targetPeer.server.SetBandwidthBytesPerSecond(0)
		targetPeer.bandwidthLimit = 0
		condition.RestoredAt = time.Now().UTC()
		report.Conditions[len(report.Conditions)-1] = condition
	}

	// 5. CPU load: start a real local CPU burner and update the scorer's CPU
	// input. The telemetry report labels the CPU value as configured input.
	appliedAt = time.Now().UTC()
	condition = DynamicCondition{Name: "high-cpu-load", Type: ConditionLocalCPU, PeerID: target, AppliedAt: appliedAt, Source: "local_cpu_burner_plus_simulated_input", Executed: target != ""}
	var cpuLoad *LoadController
	if targetPeer := runner.findPeer(target); targetPeer != nil {
		targetPeer.peer.CPUPercent = cfg.DegradedCPUPercent
		targetPeer.peer.MemoryPercent = cfg.DegradedMemoryPercent
		cpuLoad = StartCPULoad(cfg.CPULoadWorkers)
		condition.Parameters = map[string]any{"cpu_percent": cfg.DegradedCPUPercent, "memory_percent": cfg.DegradedMemoryPercent, "burner_workers": cfg.CPULoadWorkers}
	} else {
		condition.ExecutionNote = "no selected peer to load"
	}
	report.Conditions = append(report.Conditions, condition)
	runner.waitScenario(ctx)
	runner.refreshTelemetry(ctx)
	cpuRecords, cpuSummary := runner.runPhase(ctx, "high-cpu-load", ConditionLocalCPU, Wayfinder, appliedAt)
	if cpuLoad != nil {
		cpuLoad.Stop()
	}
	report.Records = append(report.Records, cpuRecords...)
	report.Scenarios = append(report.Scenarios, runner.scenarioReport("high-cpu-load", ConditionLocalCPU, cpuRecords, cpuSummary))
	if targetPeer := runner.findPeer(target); targetPeer != nil {
		targetPeer.peer.CPUPercent = targetPeer.initialCPU
		targetPeer.peer.MemoryPercent = targetPeer.initialMemory
		condition.RestoredAt = time.Now().UTC()
		report.Conditions[len(report.Conditions)-1] = condition
	}

	// 6. Recovery: all conditions are restored before this measured phase.
	appliedAt = time.Now().UTC()
	report.Conditions = append(report.Conditions, DynamicCondition{
		Name: "recovery", Type: ConditionRecovery, AppliedAt: appliedAt, Source: "restored_conditions_plus_measured_http", Executed: true,
		Parameters: map[string]any{"peer_id": target},
	})
	runner.waitScenario(ctx)
	runner.refreshTelemetry(ctx)
	recoveryRecords, recoverySummary := runner.runPhase(ctx, "recovery", ConditionRecovery, Wayfinder, appliedAt)
	report.Records = append(report.Records, recoveryRecords...)
	report.Scenarios = append(report.Scenarios, runner.scenarioReport("recovery", ConditionRecovery, recoveryRecords, recoverySummary))

	report.Summary = summarizeDynamic(report)
	if err := WriteDynamicJSONReport(cfg.OutputJSON, report); err != nil {
		return DynamicExperimentReport{}, err
	}
	if err := WriteDynamicCSVReport(cfg.OutputCSV, report.Records); err != nil {
		return DynamicExperimentReport{}, err
	}
	return report, nil
}

func newDynamicRunner(cfg DynamicExperimentConfig, scoringConfig config.Config) (*dynamicRunner, error) {
	runner := &dynamicRunner{
		cfg:            cfg,
		engine:         scoring.NewEngine(scoringConfig.Scoring),
		imageName:      filepath.Base(cfg.ImageFile),
		clientLocality: models.Locality{Region: "local", Zone: "local-zone", Rack: "client"},
	}
	for index := 0; index < cfg.PeerCount; index++ {
		delay := cfg.InitialLatencyBase + time.Duration(index)*cfg.InitialLatencyStep
		server, err := NewServer(ServerConfig{
			Name:                    fmt.Sprintf("peer-%c", 'A'+rune(index)),
			ImagePath:               cfg.ImageFile,
			ListenAddr:              "127.0.0.1:0",
			MaxConcurrentTransfers:  4,
			BandwidthBytesPerSecond: 0,
		})
		if err != nil {
			runner.close()
			return nil, err
		}
		if err := server.Start(); err != nil {
			runner.close()
			return nil, err
		}
		server.SetResponseDelay(delay)
		// Peer A: low latency + low load. Peer B: medium latency + medium
		// load. Peer C: high latency + low load. Peer D (optional): medium
		// latency + medium load.
		cpuPercent, memoryPercent := cfg.InitialCPUPercent, cfg.InitialMemoryPercent
		if index == 1 || index == 3 {
			cpuPercent, memoryPercent = cfg.MediumCPUPercent, cfg.MediumMemoryPercent
		}
		peer := NewPeer(
			server.Name(), server.URL(),
			models.Locality{Region: "local", Zone: "local-zone", Rack: server.Name()},
			models.HealthHealthy, cpuPercent, memoryPercent, 0, 0, runner.imageName,
		)
		peer.Server = server
		runner.peers = append(runner.peers, &dynamicPeer{peer: peer, server: server, initialDelay: delay, initialCPU: cpuPercent, initialMemory: memoryPercent})
		runner.imageSize = server.ImageSize()
		runner.imageSHA = server.ImageSHA256()
	}
	return runner, nil
}

func (r *dynamicRunner) close() {
	closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, peer := range r.peers {
		_ = peer.server.Close(closeCtx)
	}
}

func (r *dynamicRunner) findPeer(id string) *dynamicPeer {
	for _, peer := range r.peers {
		if peer.peer.ID == id {
			return peer
		}
	}
	return nil
}

func (r *dynamicRunner) waitScenario(ctx context.Context) {
	if r.cfg.ScenarioDuration <= 0 {
		return
	}
	Wait(r.cfg.ScenarioDuration, ctx.Done())
}

// refreshTelemetry re-probes every peer. It runs on the runner goroutine
// between phases, so peer state is not mutated while phase workers read it.
func (r *dynamicRunner) refreshTelemetry(ctx context.Context) {
	for _, dynamic := range r.peers {
		rtt, err := ProbeRTT(ctx, dynamic.peer.Endpoint)
		if err == nil {
			dynamic.peer.RTTMs = float64(rtt.Microseconds()) / 1000.0
			dynamic.lastProbeError = ""
			continue
		}
		// A probe failure is recorded rather than replaced with an invented
		// latency value; the previous measured RTT is kept.
		dynamic.lastProbeError = err.Error()
	}
	if r.cfg.TelemetryInterval > 0 {
		Wait(r.cfg.TelemetryInterval, ctx.Done())
	}
}

func (r *dynamicRunner) telemetry() []DynamicPeerTelemetry {
	result := make([]DynamicPeerTelemetry, 0, len(r.peers))
	for _, dynamic := range r.peers {
		stats := dynamic.server.Stats()
		health := dynamic.peer.Health
		ready := stats.Healthy
		if !ready {
			health = models.HealthUnhealthy
		}
		result = append(result, DynamicPeerTelemetry{
			PeerID:                       dynamic.peer.ID,
			Health:                       health,
			Ready:                        ready,
			Locality:                     dynamic.peer.Locality,
			LatencyMs:                    dynamic.peer.RTTMs,
			LatencySource:                "measured_http_health_probe",
			CPUPercent:                   dynamic.peer.CPUPercent,
			CPUSource:                    "configured_experiment_input",
			MemoryPercent:                dynamic.peer.MemoryPercent,
			MemorySource:                 "configured_experiment_input",
			PacketLossPercent:            dynamic.peer.PacketLossPercent,
			PacketLossSource:             "simulated_experiment_input",
			ActiveTransfers:              stats.ActiveTransfers,
			ActiveTransfersSource:        "measured_server_stats",
			BandwidthLimitBytesPerSecond: dynamic.bandwidthLimit,
			BandwidthSource:              "configured_server_rate_limit",
			ServerHealthError:            dynamic.lastProbeError,
		})
	}
	return result
}

func (r *dynamicRunner) scores(image string) ([]DynamicPeerScore, models.SelectionResult) {
	snapshots := make([]models.PeerSnapshot, 0, len(r.peers))
	for _, dynamic := range r.peers {
		snapshots = append(snapshots, dynamic.peer.Snapshot(image))
	}
	decision := r.engine.SelectBestPeer(snapshots, image, r.clientLocality)
	byID := make(map[string]models.ScoreBreakdown, len(decision.CandidateScores))
	for _, breakdown := range decision.CandidateScores {
		byID[breakdown.PeerID] = breakdown
	}
	result := make([]DynamicPeerScore, 0, len(r.peers))
	for _, dynamic := range r.peers {
		breakdown := byID[dynamic.peer.ID]
		result = append(result, DynamicPeerScore{
			PeerID:               breakdown.PeerID,
			Eligible:             breakdown.Eligible,
			IneligibilityReason:  breakdown.IneligibilityReason,
			TotalScore:           breakdown.TotalScore,
			NormalizedLatency:    breakdown.NormalizedLatency,
			NormalizedLoad:       breakdown.NormalizedLoad,
			NormalizedTransfers:  breakdown.NormalizedTransfers,
			NormalizedPacketLoss: breakdown.NormalizedPacketLoss,
			NormalizedLocality:   breakdown.NormalizedLocality,
			WeightedLatency:      breakdown.WeightedLatency,
			WeightedLoad:         breakdown.WeightedLoad,
			WeightedTransfers:    breakdown.WeightedTransfers,
			WeightedPacketLoss:   breakdown.WeightedPacketLoss,
			WeightedLocality:     breakdown.WeightedLocality,
			HealthPenalty:        breakdown.HealthPenalty,
		})
	}
	return result, decision
}

func (r *dynamicRunner) runPhase(ctx context.Context, scenario string, conditionType DynamicConditionType, method Strategy, conditionAppliedAt time.Time) ([]DynamicDecisionRecord, TransferSummary) {
	traces := make(map[string]dynamicTrace)
	var traceMu sync.Mutex
	metrics := NewTransferMetrics()
	executor := NewExecutor(func() []*Peer {
		peers := make([]*Peer, 0, len(r.peers))
		for _, dynamic := range r.peers {
			peers = append(peers, dynamic.peer)
		}
		return peers
	}(), r.engine, func() *Downloader {
		downloader := NewDownloader(r.cfg.RequestTimeout)
		downloader.ExpectedSHA256 = r.imageSHA
		return downloader
	}(), metrics, r.cfg.Seed+int64(len(scenario)))
	executor.Observer = func(request ExecutionRequest, _ []RankedPeer, decision models.SelectionResult) {
		scores, _ := r.scores(request.Image)
		traceMu.Lock()
		traces[request.RequestID] = dynamicTrace{timestamp: time.Now().UTC(), scores: scores, telemetry: r.telemetry(), decision: decision}
		traceMu.Unlock()
	}
	records, err := runDynamicRequests(ctx, executor, scenario, method, r.imageName, r.clientLocality, r.cfg.RequestsPerScenario, r.cfg.Concurrency, r.cfg.RequestTimeout)
	if err != nil {
		return nil, TransferSummary{}
	}
	result := make([]DynamicDecisionRecord, 0, len(records))
	selectedCounts := make(map[string]int)
	for _, execution := range records {
		traceMu.Lock()
		trace, ok := traces[execution.RequestID]
		traceMu.Unlock()
		if !ok {
			trace = dynamicTrace{timestamp: time.Now().UTC(), scores: mustScores(r, r.imageName), telemetry: r.telemetry()}
		}
		reason := string(method) + " selection (scores recorded for audit only; not score-based)"
		if method == Wayfinder && trace.decision.Reason != "" {
			reason = trace.decision.Reason
		}
		detection := 0.0
		if !conditionAppliedAt.IsZero() {
			detection = float64(trace.timestamp.Sub(conditionAppliedAt).Microseconds()) / 1000.0
			if detection < 0 {
				detection = 0
			}
		}
		selected := execution.SelectedPeer
		if selected != "" {
			selectedCounts[selected]++
		}
		result = append(result, DynamicDecisionRecord{
			Timestamp: trace.timestamp, ExperimentID: r.cfg.ExperimentID, Scenario: scenario, ConditionType: conditionType, SelectionMethod: method,
			RequestID: execution.RequestID, Image: r.imageName, ImageSizeBytes: r.imageSize, ImageSHA256: r.imageSHA, PeerScores: trace.scores,
			Telemetry: trace.telemetry, SelectedPeer: selected, SelectionReason: reason, Fallback: execution.Fallback, RegistryFallback: execution.RegistryFallback,
			DetectionLatencyMs: detection, Transfer: execution,
		})
	}
	summary := metrics.Summary()
	return result, summary
}

func mustScores(r *dynamicRunner, image string) []DynamicPeerScore {
	scores, _ := r.scores(image)
	return scores
}

func (r *dynamicRunner) scenarioReport(name string, conditionType DynamicConditionType, records []DynamicDecisionRecord, summary TransferSummary) DynamicScenarioReport {
	selected := make(map[string]int)
	for _, record := range records {
		if record.SelectedPeer != "" {
			selected[record.SelectedPeer]++
		}
	}
	return DynamicScenarioReport{Name: name, ConditionType: conditionType, StartedAt: firstTimestamp(records), EndedAt: lastTimestamp(records), DecisionCount: len(records), Transfer: summary, SelectedPeers: selected}
}

// firstTimestamp returns the earliest decision timestamp in the phase. Records
// are indexed by request slot, so under concurrency the slot order is not the
// chronological order.
func firstTimestamp(records []DynamicDecisionRecord) time.Time {
	var earliest time.Time
	for _, record := range records {
		if record.Timestamp.IsZero() {
			continue
		}
		if earliest.IsZero() || record.Timestamp.Before(earliest) {
			earliest = record.Timestamp
		}
	}
	return earliest
}

// lastTimestamp returns the latest decision timestamp in the phase.
func lastTimestamp(records []DynamicDecisionRecord) time.Time {
	var latest time.Time
	for _, record := range records {
		if record.Timestamp.After(latest) {
			latest = record.Timestamp
		}
	}
	return latest
}

func runDynamicRequests(ctx context.Context, executor *Executor, scenario string, method Strategy, image string, locality models.Locality, requests, workers int, timeout time.Duration) ([]ExecutionRecord, error) {
	jobs := make(chan int)
	records := make([]ExecutionRecord, requests)
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func() {
			defer wg.Done()
			for index := range jobs {
				requestCtx, cancel := context.WithTimeout(ctx, timeout)
				records[index] = executor.Execute(requestCtx, ExecutionRequest{RequestID: fmt.Sprintf("%s-%s-%04d", scenario, method, index), Strategy: method, Image: image, ClientLocality: locality})
				cancel()
			}
		}()
	}
	go func() {
		defer close(jobs)
		for index := 0; index < requests; index++ {
			select {
			case jobs <- index:
			case <-ctx.Done():
				return
			}
		}
	}()
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return records, nil
}

func summarizeDynamic(report DynamicExperimentReport) DynamicExperimentSummary {
	summary := DynamicExperimentSummary{PeerSelectionCount: make(map[string]int), ScenarioCount: len(report.Scenarios), ConditionChangeCount: 0}
	lastSelected := ""
	for _, record := range report.Records {
		summary.Decisions++
		summary.TransferAttempts += len(record.Transfer.Attempts)
		if !record.Transfer.Success {
			summary.TransferFailures++
		}
		for _, attempt := range record.Transfer.Attempts {
			summary.BytesTransferred += attempt.Bytes
		}
		if record.Fallback {
			summary.FallbackCount++
		}
		if record.RegistryFallback {
			summary.RegistryFallbackCount++
		}
		if record.SelectedPeer != "" {
			summary.PeerSelectionCount[record.SelectedPeer]++
			if lastSelected != "" && lastSelected != record.SelectedPeer {
				summary.ObservedSelectionShift++
			}
			lastSelected = record.SelectedPeer
		}
	}
	for _, condition := range report.Conditions {
		if condition.Executed && condition.Name != "initial" {
			summary.ConditionChangeCount++
		}
	}
	return summary
}

func validateDynamicConfig(cfg DynamicExperimentConfig) error {
	if cfg.ImageFile == "" {
		return fmt.Errorf("image file is required")
	}
	if cfg.PeerCount < 3 || cfg.PeerCount > 4 {
		return fmt.Errorf("peer count must be 3 or 4")
	}
	if cfg.RequestsPerScenario <= 0 || cfg.Concurrency <= 0 || cfg.RequestTimeout <= 0 {
		return fmt.Errorf("requests, concurrency, and timeout must be positive")
	}
	if cfg.InitialCPUPercent < 0 || cfg.InitialCPUPercent > 100 || cfg.InitialMemoryPercent < 0 || cfg.InitialMemoryPercent > 100 {
		return fmt.Errorf("initial CPU and memory must be between 0 and 100")
	}
	if cfg.MediumCPUPercent < 0 || cfg.MediumCPUPercent > 100 || cfg.MediumMemoryPercent < 0 || cfg.MediumMemoryPercent > 100 {
		return fmt.Errorf("medium CPU and memory must be between 0 and 100")
	}
	if cfg.DegradedCPUPercent < 0 || cfg.DegradedCPUPercent > 100 || cfg.DegradedMemoryPercent < 0 || cfg.DegradedMemoryPercent > 100 {
		return fmt.Errorf("degraded CPU and memory must be between 0 and 100")
	}
	if cfg.DegradedPacketLoss < 0 || cfg.DegradedPacketLoss > 100 {
		return fmt.Errorf("degraded packet loss must be between 0 and 100")
	}
	if cfg.DegradedBandwidth <= 0 {
		return fmt.Errorf("degraded bandwidth must be positive")
	}
	if cfg.NetworkMode != "simulated" && cfg.NetworkMode != "tc-netem" {
		return fmt.Errorf("network mode must be simulated or tc-netem")
	}
	return nil
}

func WriteDynamicJSONReport(path string, report DynamicExperimentReport) error {
	if path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create dynamic report directory: %w", err)
	}
	file, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("create dynamic JSON report: %w", err)
	}
	defer file.Close()
	encoder := json.NewEncoder(file)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(report); err != nil {
		return fmt.Errorf("write dynamic JSON report: %w", err)
	}
	return nil
}

func WriteDynamicCSVReport(path string, records []DynamicDecisionRecord) error {
	if path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create dynamic CSV directory: %w", err)
	}
	file, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("create dynamic CSV report: %w", err)
	}
	defer file.Close()
	writer := csv.NewWriter(file)
	header := []string{"timestamp", "experiment_id", "scenario", "condition_type", "selection_method", "request_id", "image", "image_size_bytes", "image_sha256", "selected_peer", "selection_reason", "fallback", "registry_fallback", "detection_latency_ms", "transfer_success", "transfer_total_duration_ms", "bytes_transferred", "failure_reason", "peer_scores_json", "telemetry_json", "attempts_json"}
	if err := writer.Write(header); err != nil {
		return fmt.Errorf("write dynamic CSV header: %w", err)
	}
	for _, record := range records {
		scores, _ := json.Marshal(record.PeerScores)
		telemetry, _ := json.Marshal(record.Telemetry)
		attempts, _ := json.Marshal(record.Transfer.Attempts)
		row := []string{
			record.Timestamp.UTC().Format(time.RFC3339Nano), record.ExperimentID, record.Scenario, string(record.ConditionType), string(record.SelectionMethod), record.RequestID,
			record.Image, strconv.FormatInt(record.ImageSizeBytes, 10), record.ImageSHA256, record.SelectedPeer, record.SelectionReason, strconv.FormatBool(record.Fallback), strconv.FormatBool(record.RegistryFallback),
			strconv.FormatFloat(record.DetectionLatencyMs, 'f', 3, 64), strconv.FormatBool(record.Transfer.Success), strconv.FormatFloat(record.Transfer.TotalDurationMs, 'f', 3, 64),
			strconv.FormatInt(totalAttemptBytes(record.Transfer.Attempts), 10), record.Transfer.Reason, string(scores), string(telemetry), string(attempts),
		}
		if err := writer.Write(row); err != nil {
			return fmt.Errorf("write dynamic CSV row: %w", err)
		}
	}
	writer.Flush()
	if err := writer.Error(); err != nil {
		return fmt.Errorf("flush dynamic CSV report: %w", err)
	}
	return nil
}

func totalAttemptBytes(attempts []DownloadResult) int64 {
	var total int64
	for _, attempt := range attempts {
		total += attempt.Bytes
	}
	return total
}
