package bench

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"sort"
	"sync"
	"time"

	"wayfinder/internal/config"
	"wayfinder/internal/models"
	"wayfinder/internal/observability"
	"wayfinder/internal/scoring"
	"wayfinder/internal/transfer"
)

// peerBaseline is the complete starting condition for one peer in one
// scenario. Keeping it in a single value makes it explicit which fields a
// scenario varies and lets the scenario setup be asserted in tests.
type peerBaseline struct {
	delay         time.Duration
	cpu           float64
	memory        float64
	packetLoss    float64
	bandwidth     int64
	maxConcurrent int
	locality      models.Locality
}

// peer is one benchmark peer: an HTTP server plus the scorer-facing view.
type peer struct {
	view   *transfer.Peer
	server *transfer.Server

	// baseline is the profile this peer is reset to before its scenario runs.
	// It is replaced per scenario by runner.baselineFor.
	baseline peerBaseline
	// bandwidthLimit mirrors the rate limit currently applied to the server.
	bandwidthLimit int64
}

// runner owns the peers and the scoring engine for one benchmark invocation.
type runner struct {
	cfg     Config
	engine  *scoring.Engine
	peers   []*peer
	metrics *observability.WayfinderMetrics

	imageName string
	imageSize int64
	imageSHA  string

	locality models.Locality
}

// Run executes the scenario matrix and writes the JSON and CSV results.
func Run(ctx context.Context, cfg Config) (Report, error) {
	normalized, err := normalizeConfig(cfg)
	if err != nil {
		return Report{}, err
	}
	if ctx == nil {
		ctx = context.Background()
	}

	scoringConfig := config.DefaultConfig()
	if normalized.ConfigPath != "" {
		loaded, err := config.LoadConfig(normalized.ConfigPath)
		if err != nil {
			return Report{}, err
		}
		scoringConfig = *loaded
	}

	r := &runner{
		cfg:       normalized,
		engine:    scoring.NewEngine(scoringConfig.Scoring),
		metrics:   observability.MustNewWayfinderMetrics(),
		imageName: baseName(normalized.ImageFile),
		locality:  models.Locality{Region: "local", Zone: "local-zone", Rack: "client"},
	}
	if err := r.startPeers(); err != nil {
		r.close()
		return Report{}, err
	}
	defer r.close()

	report := Report{
		ExperimentID:   normalized.ExperimentID,
		GeneratedAt:    time.Now().UTC(),
		ImageFile:      normalized.ImageFile,
		ImageSizeBytes: r.imageSize,
		ImageSHA256:    r.imageSHA,
		ConfigPath:     normalized.ConfigPath,
		Config:         normalized,
		Environment:    currentEnvironment(normalized),
		Metrics:        append([]string(nil), documentedMetrics...),
		Scenarios:      make([]ScenarioResult, 0, len(normalized.Scenarios)),
	}

	var rows []DecisionRecord
	for _, name := range normalized.Scenarios {
		spec, ok := scenarioSpecs[name]
		if !ok {
			return Report{}, fmt.Errorf("unknown scenario %q", name)
		}
		result, scenarioRows := r.runScenario(ctx, spec)
		report.Scenarios = append(report.Scenarios, result)
		rows = append(rows, scenarioRows...)
	}

	report.Summary = summarize(report)
	// The same per-request records that the CSV receives, so the JSON report
	// carries the captured decision evidence too.
	report.Records = rows

	if normalized.OutputJSON != "" {
		if err := writeJSON(normalized.OutputJSON, report); err != nil {
			return Report{}, err
		}
	}
	if normalized.OutputCSV != "" {
		if err := writeCSV(normalized.OutputCSV, rows); err != nil {
			return Report{}, err
		}
	}
	return report, nil
}

// baselineFor returns the per-peer starting condition for a scenario.
//
// The default profile staggers latency per peer index (2 ms, 8 ms, 14 ms with
// the shipped defaults) so that most scenarios have a clear best and worst
// peer. The equal-peers scenario is the one exception: it exists specifically
// to compare strategies on identical peers, so it drops the latency stagger
// and gives every peer the same locality, which makes every scoring factor
// identical across peers. No other scenario's baseline is affected.
func (r *runner) baselineFor(scenario string, index int) peerBaseline {
	baseline := peerBaseline{
		delay:         r.cfg.BaselineLatency + time.Duration(index)*r.cfg.LatencyStep,
		cpu:           r.cfg.BaselineCPU,
		memory:        r.cfg.BaselineMemory,
		packetLoss:    0,
		bandwidth:     0,
		maxConcurrent: r.cfg.MaxConcurrent,
		locality:      models.Locality{Region: "local", Zone: "local-zone", Rack: fmt.Sprintf("peer-%c", 'A'+rune(index))},
	}
	if scenario == ScenarioEqualPeers {
		baseline.delay = r.cfg.BaselineLatency
		// One shared rack for every peer, so the locality factor is identical
		// for all of them rather than merely equal in distance.
		baseline.locality = models.Locality{Region: "local", Zone: "local-zone", Rack: "peer"}
	}
	return baseline
}

func (r *runner) startPeers() error {
	// Peers are created with the default staggered profile; every scenario
	// applies its own baseline through resetPeers before measuring.
	fallback := ScenarioRecovery
	for index := 0; index < r.cfg.PeerCount; index++ {
		baseline := r.baselineFor(fallback, index)
		server, err := transfer.NewServer(transfer.ServerConfig{
			Name:                    fmt.Sprintf("peer-%c", 'A'+rune(index)),
			ImagePath:               r.cfg.ImageFile,
			ListenAddr:              "127.0.0.1:0",
			MaxConcurrentTransfers:  baseline.maxConcurrent,
			BandwidthBytesPerSecond: baseline.bandwidth,
		})
		if err != nil {
			return fmt.Errorf("start peer %d: %w", index, err)
		}
		if err := server.Start(); err != nil {
			return fmt.Errorf("start peer %d: %w", index, err)
		}
		server.SetResponseDelay(baseline.delay)
		view := transfer.NewPeer(
			server.Name(), server.URL(),
			baseline.locality,
			models.HealthHealthy, baseline.cpu, baseline.memory, 0, baseline.packetLoss, r.imageName,
		)
		view.Server = server
		r.peers = append(r.peers, &peer{
			view:           view,
			server:         server,
			baseline:       baseline,
			bandwidthLimit: baseline.bandwidth,
		})
		r.imageSize = server.ImageSize()
		r.imageSHA = server.ImageSHA256()
	}
	return nil
}

func (r *runner) close() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for _, p := range r.peers {
		_ = p.server.Close(ctx)
	}
}

func (r *runner) peerViews() []*transfer.Peer {
	views := make([]*transfer.Peer, 0, len(r.peers))
	for _, p := range r.peers {
		views = append(views, p.view)
	}
	return views
}

func (r *runner) byName(name string) *peer {
	if name == "" {
		return nil
	}
	for _, p := range r.peers {
		if p.view.ID == name {
			return p
		}
	}
	return nil
}

// runScenario establishes the condition, measures every strategy against the
// same peers, then restores the condition.
func (r *runner) runScenario(ctx context.Context, spec scenarioSpec) (ScenarioResult, []DecisionRecord) {
	r.resetPeers(spec.Name)
	restore, affected, executed, skipReason := r.applyScenario(spec)

	result := ScenarioResult{
		Name:            spec.Name,
		Description:     spec.Description,
		ConditionKind:   spec.Kind,
		ConditionSource: spec.Source,
		Executed:        executed,
		SkipReason:      skipReason,
		AffectedPeer:    affected,
		Profiles:        r.profiles(),
		Strategies:      []StrategyResult{},
	}
	if !executed {
		// A skipped scenario produces no measurement and no rows. It is
		// reported as not executed rather than filled with placeholder values.
		return result, nil
	}

	r.settle(ctx)
	r.refreshTelemetry(ctx)

	var rows []DecisionRecord
	for _, strategy := range r.cfg.Strategies {
		summary, strategyRows := r.measure(ctx, spec.Name, strategy)
		result.Strategies = append(result.Strategies, summary)
		rows = append(rows, strategyRows...)
	}

	restore()
	r.settle(ctx)
	return result, rows
}

// measure runs one strategy's workload and returns its measured summary. The
// comparison is only the selection strategy: the peers, image, engine, and
// downloader are identical for every strategy.
func (r *runner) measure(ctx context.Context, scenario string, strategy transfer.Strategy) (StrategyResult, []DecisionRecord) {
	executor := transfer.NewExecutor(r.peerViews(), r.engine, func() *transfer.Downloader {
		downloader := transfer.NewDownloader(r.cfg.RequestTimeout)
		downloader.ExpectedSHA256 = r.imageSHA
		return downloader
	}(), nil, r.cfg.Seed+int64(len(scenario)))

	// Capture the decision the existing executor actually made, per request.
	// This is pure instrumentation: it observes the transfer layer's existing
	// DecisionObserver hook and never re-runs or re-implements scoring.
	decisions := newDecisionStore(r.cfg.Requests)
	executor.Observer = func(request transfer.ExecutionRequest, _ []transfer.RankedPeer, decision models.SelectionResult) {
		decisions.put(request.RequestID, decisionEvidence{
			SelectedPeer:    decision.SelectedPeerID,
			SelectedScore:   decision.SelectedScore,
			Reason:          decision.Reason,
			CandidateScores: decision.CandidateScores,
		})
	}

	records := r.execute(ctx, executor, scenario, strategy)
	summary := r.summarizeStrategy(strategy, records)
	if scrape, err := r.metrics.Registry.Gather(); err == nil {
		summary.MetricsSnapshot = scrape
	}
	return summary, r.recordsToRows(scenario, strategy, records, decisions)
}

// execute issues the configured number of requests with the configured
// concurrency. Every transfer is a real HTTP request against a local peer.
func (r *runner) execute(ctx context.Context, executor *transfer.Executor, scenario string, strategy transfer.Strategy) []transfer.ExecutionRecord {
	records := make([]transfer.ExecutionRecord, r.cfg.Requests)
	workers := r.cfg.Concurrency
	if workers > r.cfg.Requests {
		workers = r.cfg.Requests
	}
	if workers <= 0 {
		return records
	}

	jobs := make(chan int)
	var wg sync.WaitGroup
	wg.Add(workers)
	for worker := 0; worker < workers; worker++ {
		go func() {
			defer wg.Done()
			for index := range jobs {
				requestCtx, cancel := context.WithTimeout(ctx, r.cfg.RequestTimeout)
				records[index] = executor.Execute(requestCtx, transfer.ExecutionRequest{
					RequestID:      fmt.Sprintf("%s-%s-%04d", scenario, strategy, index),
					Strategy:       strategy,
					Image:          r.imageName,
					ClientLocality: r.locality,
				})
				cancel()
			}
		}()
	}
	for index := 0; index < r.cfg.Requests; index++ {
		select {
		case jobs <- index:
		case <-ctx.Done():
			close(jobs)
			wg.Wait()
			return records
		}
	}
	close(jobs)
	wg.Wait()
	return records
}

// summarizeStrategy computes every reported metric from real transfer records
// and mirrors the outcomes into the Prometheus registry.
func (r *runner) summarizeStrategy(strategy transfer.Strategy, records []transfer.ExecutionRecord) StrategyResult {
	summary := StrategyResult{
		Strategy:          string(strategy),
		Requests:          len(records),
		SelectedPeerCount: map[string]int{},
		SelectionShare:    map[string]float64{},
	}
	totalDurations := make([]float64, 0, len(records))
	var attemptDurations []float64
	var totalDuration float64
	var totalBytes int64

	for _, record := range records {
		if record.RegistryFallback {
			summary.RegistryFallbacks++
			r.metrics.RecordRegistryFallback("benchmark")
		}
		if record.Fallback {
			summary.FallbackCount++
			r.metrics.RecordFallback(string(strategy))
		}
		if record.SelectedPeer != "" {
			summary.SelectedPeerCount[record.SelectedPeer]++
		}
		summary.TotalAttempts += len(record.Attempts)
		for _, attempt := range record.Attempts {
			attemptDurations = append(attemptDurations, attempt.DurationMs)
			totalDuration += attempt.DurationMs
			totalBytes += attempt.Bytes
			if attempt.Success {
				r.metrics.RecordTransferAttempt(attempt.PeerID, string(strategy),
					time.Duration(attempt.DurationMs*float64(time.Millisecond)), attempt.Bytes, true, "")
			} else {
				summary.FailedAttempts++
				r.metrics.RecordTransferAttempt(attempt.PeerID, string(strategy), 0, 0, false, classifyFailure(attempt.Error))
			}
		}
		if record.Success {
			summary.SuccessfulTransfers++
		} else {
			summary.FailedTransfers++
		}
		if record.TotalDurationMs > 0 {
			totalDurations = append(totalDurations, record.TotalDurationMs)
		}
	}

	summary.BytesTransferred = totalBytes
	if len(totalDurations) > 0 {
		summary.AverageTransferMs = mean(totalDurations)
		summary.MedianTransferMs = percentile(totalDurations, 0.5)
		summary.P95TransferMs = percentile(totalDurations, 0.95)
		summary.MinTransferMs = minOf(totalDurations)
		summary.MaxTransferMs = maxOf(totalDurations)
	}
	if len(attemptDurations) > 0 {
		summary.AverageAttemptMs = mean(attemptDurations)
	}
	if summary.Requests > 0 {
		summary.FailureRate = float64(summary.FailedTransfers) / float64(summary.Requests)
		summary.FallbackRate = float64(summary.FallbackCount) / float64(summary.Requests)
		summary.RegistryFallbackRate = float64(summary.RegistryFallbacks) / float64(summary.Requests)
		for peerID, count := range summary.SelectedPeerCount {
			summary.SelectionShare[peerID] = float64(count) / float64(summary.Requests)
		}
	}
	if strategy == transfer.Wayfinder {
		// Only adaptive selection is a scoring decision; the baseline modes
		// record their selections for the distribution but do not claim scores.
		r.publishScores()
	}
	return summary
}

// publishScores refreshes the per-peer score and eligibility gauges from the
// current peer view, mirroring what the Kubernetes agent publishes.
func (r *runner) publishScores() {
	snapshots := make([]models.PeerSnapshot, 0, len(r.peers))
	for _, p := range r.peers {
		snapshots = append(snapshots, p.view.Snapshot(r.imageName))
	}
	decision := r.engine.SelectBestPeer(snapshots, r.imageName, r.locality)
	samples := make([]observability.PeerScoreSample, 0, len(decision.CandidateScores))
	for _, breakdown := range decision.CandidateScores {
		samples = append(samples, observability.PeerScoreSample{
			PeerID:   breakdown.PeerID,
			Score:    breakdown.TotalScore,
			Eligible: breakdown.Eligible,
		})
	}
	for _, p := range r.peers {
		r.metrics.PeerScore.Set(scoreOf(samples, p.view.ID), p.view.ID)
		if !isEligible(samples, p.view.ID) {
			r.metrics.PeerEligible.Set(0, p.view.ID)
		} else {
			r.metrics.PeerEligible.Set(1, p.view.ID)
		}
	}
}

func scoreOf(samples []observability.PeerScoreSample, peerID string) float64 {
	for _, sample := range samples {
		if sample.PeerID == peerID {
			return sample.Score
		}
	}
	return 0
}

func isEligible(samples []observability.PeerScoreSample, peerID string) bool {
	for _, sample := range samples {
		if sample.PeerID == peerID {
			return sample.Eligible
		}
	}
	return false
}

func classifyFailure(errText string) string {
	switch {
	case errText == "":
		return "unknown"
	case containsAny(errText, "checksum"):
		return "checksum_mismatch"
	case containsAny(errText, "status 503", "503"):
		return "http_unavailable"
	case containsAny(errText, "timeout", "deadline exceeded"):
		return "timeout"
	case containsAny(errText, "connection refused", "connectex", "connection reset"):
		return "connection_error"
	default:
		return "transfer_error"
	}
}

func containsAny(value string, needles ...string) bool {
	for _, needle := range needles {
		if len(needle) > 0 && len(value) >= len(needle) {
			for i := 0; i+len(needle) <= len(value); i++ {
				if value[i:i+len(needle)] == needle {
					return true
				}
			}
		}
	}
	return false
}

// decisionEvidence is the scoring decision the transfer executor made for one
// request, exactly as the existing scoring engine produced it. The values are
// captured, never recomputed, so a recorded decision can always be traced back
// to the algorithm that made it.
type decisionEvidence struct {
	SelectedPeer    string
	SelectedScore   float64
	Reason          string
	CandidateScores []models.ScoreBreakdown
}

// decisionStore correlates captured decisions with benchmark request IDs.
//
// The executor invokes the observer from each worker goroutine, so access is
// synchronized. Correlation is by RequestID, which the benchmark generates
// uniquely per request, so observer call order and request completion order are
// both irrelevant.
type decisionStore struct {
	mu      sync.RWMutex
	entries map[string]decisionEvidence
}

func newDecisionStore(capacity int) *decisionStore {
	if capacity < 0 {
		capacity = 0
	}
	return &decisionStore{entries: make(map[string]decisionEvidence, capacity)}
}

func (s *decisionStore) put(requestID string, evidence decisionEvidence) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.entries[requestID] = evidence
	s.mu.Unlock()
}

func (s *decisionStore) get(requestID string) (decisionEvidence, bool) {
	if s == nil {
		return decisionEvidence{}, false
	}
	s.mu.RLock()
	evidence, ok := s.entries[requestID]
	s.mu.RUnlock()
	return evidence, ok
}

// size reports how many decisions were captured, for diagnostics and tests.
func (s *decisionStore) size() int {
	if s == nil {
		return 0
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.entries)
}

func (r *runner) recordsToRows(scenario string, strategy transfer.Strategy, records []transfer.ExecutionRecord, decisions *decisionStore) []DecisionRecord {
	rows := make([]DecisionRecord, 0, len(records))
	for _, record := range records {
		row := DecisionRecord{
			Timestamp:        time.Now().UTC(),
			ExperimentID:     r.cfg.ExperimentID,
			Scenario:         scenario,
			Strategy:         string(strategy),
			RequestID:        record.RequestID,
			Image:            r.imageName,
			ImageSizeBytes:   r.imageSize,
			ImageSHA256:      r.imageSHA,
			Requests:         r.cfg.Requests,
			Concurrency:      r.cfg.Concurrency,
			SelectedPeer:     record.SelectedPeer,
			Fallback:         record.Fallback,
			RegistryFallback: record.RegistryFallback,
			Success:          record.Success,
			DurationMs:       record.TotalDurationMs,
			Attempts:         len(record.Attempts),
			FailureReason:    record.Reason,
		}
		for _, attempt := range record.Attempts {
			row.BytesTransferred += attempt.Bytes
			if !attempt.Success {
				row.FailedAttempts++
			}
		}
		// The first attempt identifies the peer that served the request.
		if len(record.Attempts) > 0 {
			row.Peer = record.Attempts[0].PeerID
			row.AttemptDurationMs = record.Attempts[0].DurationMs
			row.AttemptSuccess = record.Attempts[0].Success
		}
		// Attach the decision the observer captured for this exact request.
		// Baseline strategies make no scoring decision, so their evidence stays
		// empty rather than being synthesized.
		if evidence, ok := decisions.get(record.RequestID); ok {
			row.SelectedScore = evidence.SelectedScore
			row.SelectionReason = evidence.Reason
			if len(evidence.CandidateScores) > 0 {
				// models.ScoreBreakdown already carries the full factor
				// breakdown, so it is serialized as-is instead of being
				// reshaped into a new structure.
				if encoded, err := json.Marshal(evidence.CandidateScores); err == nil {
					row.CandidateScoresJSON = string(encoded)
				}
			}
		}
		rows = append(rows, row)
	}
	return rows
}

// applyScenario mutates the peers for one scenario and returns a restore
// function, the affected peer name, whether the scenario could run, and a
// reason when it could not.
func (r *runner) applyScenario(spec scenarioSpec) (restore func(), affected string, executed bool, skipReason string) {
	noop := func() {}
	// The overload/failure peer is the last peer by default so baseline-first,
	// which always picks peer A, faces a healthy peer.
	target := func(configured, fallback int) *peer {
		index := configured
		if index < 0 || index >= len(r.peers) {
			index = fallback
		}
		if index < 0 || index >= len(r.peers) {
			return nil
		}
		return r.peers[index]
	}

	switch spec.Name {
	case ScenarioEqualPeers, ScenarioRecovery:
		// resetPeers already applied this scenario's baseline profile.
		return noop, "", true, ""

	case ScenarioLatencySkew:
		p := target(r.cfg.DegradedPeer, 0)
		if p == nil {
			return noop, "", false, "no peer available"
		}
		p.server.SetResponseDelay(p.baseline.delay + r.cfg.DegradedLatency)
		return func() { p.server.SetResponseDelay(p.baseline.delay) }, p.view.ID, true, ""

	case ScenarioBandwidthSkew:
		p := target(r.cfg.DegradedPeer, 0)
		if p == nil {
			return noop, "", false, "no peer available"
		}
		p.server.SetBandwidthBytesPerSecond(r.cfg.DegradedBandwidth)
		p.bandwidthLimit = r.cfg.DegradedBandwidth
		return func() {
			p.server.SetBandwidthBytesPerSecond(p.baseline.bandwidth)
			p.bandwidthLimit = p.baseline.bandwidth
		}, p.view.ID, true, ""

	case ScenarioOverloadedPeer:
		p := target(r.cfg.OverloadedPeer, 0)
		if p == nil {
			return noop, "", false, "no peer available"
		}
		p.view.CPUPercent = r.cfg.OverloadedCPU
		p.view.MemoryPercent = r.cfg.OverloadedMemory
		// A reduced simultaneous-transfer capacity is a real server-side
		// constraint, so concurrent requests queue behind the gate.
		if err := p.server.SetMaxConcurrentTransfers(r.cfg.OverloadedMaxConc); err != nil {
			return noop, "", false, fmt.Sprintf("cannot reduce peer capacity: %v", err)
		}
		previous := p.baseline.maxConcurrent
		return func() {
			p.view.CPUPercent = p.baseline.cpu
			p.view.MemoryPercent = p.baseline.memory
			_ = p.server.SetMaxConcurrentTransfers(previous)
		}, p.view.ID, true, ""

	case ScenarioPacketLoss:
		if r.cfg.NetworkMode == "tc-netem" {
			// Real impairment is never applied automatically. The scenario is
			// reported as not executed with an explicit note.
			return noop, "", false, "tc/netem requested; real impairment is applied only through the explicit reviewed tc script, never by this runner"
		}
		p := target(r.cfg.DegradedPeer, 0)
		if p == nil {
			return noop, "", false, "no peer available"
		}
		p.view.PacketLossPercent = r.cfg.DegradedPacketLoss
		return func() { p.view.PacketLossPercent = p.baseline.packetLoss }, p.view.ID, true, ""

	case ScenarioPeerFailure:
		p := target(r.cfg.FailurePeer, 0)
		if p == nil {
			return noop, "", false, "no peer available"
		}
		p.server.SetHealthy(false)
		return func() { p.server.SetHealthy(true) }, p.view.ID, true, ""
	}
	return noop, "", false, fmt.Sprintf("scenario %q has no implementation", spec.Name)
}

// resetPeers applies the scenario's peer baseline to every peer, so each
// scenario starts from a known, explicit configuration.
func (r *runner) resetPeers(scenario string) {
	for index, p := range r.peers {
		baseline := r.baselineFor(scenario, index)
		p.server.SetHealthy(true)
		p.server.SetResponseDelay(baseline.delay)
		p.server.SetBandwidthBytesPerSecond(baseline.bandwidth)
		p.view.CPUPercent = baseline.cpu
		p.view.MemoryPercent = baseline.memory
		p.view.PacketLossPercent = baseline.packetLoss
		p.view.Locality = baseline.locality
		p.bandwidthLimit = baseline.bandwidth
		p.baseline = baseline
		// Capacity is restored best-effort: the runner only reconfigures it
		// between workloads when no transfer is active.
		_ = p.server.SetMaxConcurrentTransfers(baseline.maxConcurrent)
	}
}

func (r *runner) settle(ctx context.Context) {
	if r.cfg.SettleDelay <= 0 {
		return
	}
	transfer.Wait(r.cfg.SettleDelay, ctx.Done())
}

// refreshTelemetry re-probes every peer so the scorer sees measured RTT.
func (r *runner) refreshTelemetry(ctx context.Context) {
	for _, p := range r.peers {
		rtt, err := transfer.ProbeRTT(ctx, p.view.Endpoint)
		if err != nil {
			// The previous measured RTT is kept rather than replaced with an
			// invented value.
			continue
		}
		p.view.RTTMs = float64(rtt.Microseconds()) / 1000.0
		r.metrics.RecordPeerLatency(p.view.ID, rtt)
	}
}

func (r *runner) profiles() []PeerProfile {
	out := make([]PeerProfile, 0, len(r.peers))
	for _, p := range r.peers {
		stats := p.server.Stats()
		out = append(out, PeerProfile{
			PeerID:            p.view.ID,
			ResponseDelayMs:   float64(p.server.ResponseDelay().Microseconds()) / 1000.0,
			CPUPercent:        p.view.CPUPercent,
			MemoryPercent:     p.view.MemoryPercent,
			PacketLossPercent: p.view.PacketLossPercent,
			BandwidthBytes:    p.bandwidthLimit,
			MaxConcurrent:     p.server.MaxConcurrentTransfers(),
			Locality:          p.view.Locality,
			Healthy:           stats.Healthy && p.view.Health == models.HealthHealthy,
			HasImage:          p.view.Snapshot(r.imageName).HasImage(r.imageName),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PeerID < out[j].PeerID })
	return out
}

func currentEnvironment(cfg Config) Environment {
	hostname, _ := os.Hostname()
	return Environment{
		OS:           runtime.GOOS,
		Arch:         runtime.GOARCH,
		GoVersion:    runtime.Version(),
		NumCPU:       runtime.NumCPU(),
		Hostname:     hostname,
		NetworkMode:  cfg.NetworkMode,
		LoopbackOnly: true,
	}
}

func baseName(path string) string {
	for i := len(path) - 1; i >= 0; i-- {
		if path[i] == '/' || path[i] == '\\' {
			return path[i+1:]
		}
	}
	return path
}
