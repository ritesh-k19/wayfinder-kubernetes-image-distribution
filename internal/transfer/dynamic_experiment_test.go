package transfer

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// runTestDynamicExperiment runs the real multi-phase experiment against a
// small local image. Every assertion below is made against measured HTTP
// transfers produced by the runner.
func runTestDynamicExperiment(t *testing.T, tune func(*DynamicExperimentConfig)) DynamicExperimentReport {
	t.Helper()
	imagePath, data := writeTestImage(t, 128*1024)
	dir := t.TempDir()
	cfg := DefaultDynamicExperimentConfig()
	cfg.ExperimentID = "unit-dynamic"
	cfg.ImageFile = imagePath
	cfg.PeerCount = 3
	cfg.RequestsPerScenario = 2
	cfg.Concurrency = 1
	cfg.ScenarioDuration = 10 * time.Millisecond
	cfg.TelemetryInterval = 5 * time.Millisecond
	cfg.OutputJSON = filepath.Join(dir, "dynamic-experiment.json")
	cfg.OutputCSV = filepath.Join(dir, "dynamic-experiment.csv")
	if tune != nil {
		tune(&cfg)
	}

	report, err := RunDynamicExperiment(context.Background(), cfg)
	if err != nil {
		t.Fatalf("RunDynamicExperiment() error = %v", err)
	}
	if report.ImageSizeBytes != int64(len(data)) {
		t.Fatalf("image size = %d, want %d", report.ImageSizeBytes, len(data))
	}
	return report
}

func recordsFor(report DynamicExperimentReport, scenario string) []DynamicDecisionRecord {
	var out []DynamicDecisionRecord
	for _, record := range report.Records {
		if record.Scenario == scenario {
			out = append(out, record)
		}
	}
	return out
}

func TestDynamicExperimentGeneratesValidJSON(t *testing.T) {
	report := runTestDynamicExperiment(t, nil)

	raw, err := os.ReadFile(report.Config.OutputJSON)
	if err != nil {
		t.Fatalf("read JSON report: %v", err)
	}
	var decoded DynamicExperimentReport
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("JSON report is not valid: %v", err)
	}
	if decoded.ExperimentID != report.ExperimentID {
		t.Fatalf("decoded experiment id = %q, want %q", decoded.ExperimentID, report.ExperimentID)
	}
	if len(decoded.Records) != len(report.Records) {
		t.Fatalf("decoded records = %d, want %d", len(decoded.Records), len(report.Records))
	}
	if decoded.Summary.Decisions != len(report.Records) {
		t.Fatalf("summary decisions = %d, want %d", decoded.Summary.Decisions, len(report.Records))
	}
}

func TestDynamicExperimentGeneratesValidCSV(t *testing.T) {
	report := runTestDynamicExperiment(t, nil)

	file, err := os.Open(report.Config.OutputCSV)
	if err != nil {
		t.Fatalf("open CSV report: %v", err)
	}
	defer file.Close()
	rows, err := csv.NewReader(file).ReadAll()
	if err != nil {
		t.Fatalf("CSV report is not valid: %v", err)
	}
	if len(rows) < 2 {
		t.Fatalf("CSV has %d rows, want a header plus decision rows", len(rows))
	}
	header := rows[0]
	required := []string{"timestamp", "experiment_id", "scenario", "condition_type", "request_id", "selected_peer", "peer_scores_json", "telemetry_json"}
	index := make(map[string]int, len(header))
	for i, name := range header {
		index[name] = i
	}
	for _, name := range required {
		if _, ok := index[name]; !ok {
			t.Fatalf("CSV header missing %q: %v", name, header)
		}
	}
	if got, want := len(rows)-1, len(report.Records); got != want {
		t.Fatalf("CSV decision rows = %d, want %d", got, want)
	}
	// The nested score and telemetry columns must be machine-readable JSON.
	scoresCell := rows[1][index["peer_scores_json"]]
	var scores []DynamicPeerScore
	if err := json.Unmarshal([]byte(scoresCell), &scores); err != nil {
		t.Fatalf("peer_scores_json is not valid JSON: %v", err)
	}
	if len(scores) == 0 {
		t.Fatal("peer_scores_json is empty")
	}
	telemetryCell := rows[1][index["telemetry_json"]]
	var telemetry []DynamicPeerTelemetry
	if err := json.Unmarshal([]byte(telemetryCell), &telemetry); err != nil {
		t.Fatalf("telemetry_json is not valid JSON: %v", err)
	}
	if len(telemetry) == 0 {
		t.Fatal("telemetry_json is empty")
	}
}

func TestDynamicExperimentRecordsScoresAndSelection(t *testing.T) {
	report := runTestDynamicExperiment(t, nil)

	initial := recordsFor(report, "initial")
	if len(initial) == 0 {
		t.Fatal("no initial decisions recorded")
	}
	for _, record := range initial {
		if record.SelectionMethod != Wayfinder {
			t.Fatalf("initial record selection method = %q, want %q", record.SelectionMethod, Wayfinder)
		}
		if record.SelectedPeer == "" {
			t.Fatal("initial decision did not select a peer")
		}
		if record.SelectionReason == "" {
			t.Fatal("initial decision has no selection reason")
		}
		if len(record.PeerScores) != report.Config.PeerCount {
			t.Fatalf("recorded %d peer scores, want %d", len(record.PeerScores), report.Config.PeerCount)
		}
		if len(record.Telemetry) != report.Config.PeerCount {
			t.Fatalf("recorded %d telemetry entries, want %d", len(record.Telemetry), report.Config.PeerCount)
		}
		// Every selected peer must be eligible and carry a finite score.
		var selectedScore *DynamicPeerScore
		for i := range record.PeerScores {
			if record.PeerScores[i].PeerID == record.SelectedPeer {
				selectedScore = &record.PeerScores[i]
			}
		}
		if selectedScore == nil {
			t.Fatalf("selected peer %q missing from recorded scores", record.SelectedPeer)
		}
		if !selectedScore.Eligible {
			t.Fatalf("selected peer %q recorded as ineligible", record.SelectedPeer)
		}
		// The recorded score must match the pre-existing scoring engine.
		for _, score := range record.PeerScores {
			if !score.Eligible {
				continue
			}
			want := score.WeightedLatency + score.WeightedLoad + score.WeightedTransfers + score.WeightedPacketLoss + score.WeightedLocality + score.HealthPenalty
			if diff := want - score.TotalScore; diff > 0.0001 || diff < -0.0001 {
				t.Fatalf("peer %s weighted sum %.6f does not match total score %.6f", score.PeerID, want, score.TotalScore)
			}
		}
	}
}

func TestDynamicExperimentRecordsMeasuredTransfers(t *testing.T) {
	report := runTestDynamicExperiment(t, nil)

	for _, record := range report.Records {
		if len(record.Transfer.Attempts) == 0 {
			t.Fatalf("record %s has no measured transfer attempt", record.RequestID)
		}
		for _, attempt := range record.Transfer.Attempts {
			if attempt.Bytes != report.ImageSizeBytes {
				t.Fatalf("record %s transferred %d bytes, want %d", record.RequestID, attempt.Bytes, report.ImageSizeBytes)
			}
			if !attempt.ChecksumMatch {
				t.Fatalf("record %s checksum mismatch: %+v", record.RequestID, attempt)
			}
			if attempt.HTTPStatus != 200 {
				t.Fatalf("record %s HTTP status = %d, want 200", record.RequestID, attempt.HTTPStatus)
			}
			if attempt.DurationMs <= 0 {
				t.Fatalf("record %s has no measured duration", record.RequestID)
			}
		}
	}
}

func TestDynamicExperimentSelectedPeerFailureTriggersFallbackSelection(t *testing.T) {
	report := runTestDynamicExperiment(t, nil)

	initial := recordsFor(report, "initial")
	failure := recordsFor(report, "selected-peer-failure")
	if len(initial) == 0 || len(failure) == 0 {
		t.Fatal("missing initial or failure decisions")
	}
	initialPeer := initial[0].SelectedPeer

	// The failure condition must be recorded as executed against the peer
	// that was actually selected initially.
	var condition *DynamicCondition
	for i := range report.Conditions {
		if report.Conditions[i].Name == "selected-peer-failure" {
			condition = &report.Conditions[i]
		}
	}
	if condition == nil {
		t.Fatal("selected-peer-failure condition was not recorded")
	}
	if !condition.Executed {
		t.Fatalf("failure condition not executed: %+v", condition)
	}
	if condition.PeerID != initialPeer {
		t.Fatalf("failure targeted %q, want initially selected %q", condition.PeerID, initialPeer)
	}
	if condition.Type != ConditionMeasuredFailure {
		t.Fatalf("failure condition type = %q, want %q", condition.Type, ConditionMeasuredFailure)
	}
	if condition.RestoredAt.IsZero() {
		t.Fatal("failure condition was never restored")
	}

	for _, record := range failure {
		if record.SelectedPeer == initialPeer {
			t.Fatalf("unavailable peer %q was selected again", initialPeer)
		}
		// The failed peer must be recorded as ineligible with a reason.
		for _, score := range record.PeerScores {
			if score.PeerID == initialPeer && score.Eligible {
				t.Fatalf("unavailable peer %q recorded as eligible", initialPeer)
			}
		}
		for _, telemetry := range record.Telemetry {
			if telemetry.PeerID == initialPeer && telemetry.Ready {
				t.Fatalf("unavailable peer %q recorded as ready", initialPeer)
			}
		}
	}
}

func TestDynamicExperimentBandwidthDegradationIncreasesMeasuredDuration(t *testing.T) {
	// A small rate limit must produce measurably longer transfers than the
	// unconditioned phase. This proves the condition is applied, without
	// claiming it changed selection.
	report := runTestDynamicExperiment(t, func(cfg *DynamicExperimentConfig) {
		cfg.DegradedBandwidth = 64 * 1024
	})

	var initialTotal, degradedTotal float64
	var initialCount, degradedCount int
	for _, record := range report.Records {
		if record.SelectionMethod != Wayfinder {
			continue
		}
		switch record.Scenario {
		case "initial":
			initialTotal += record.Transfer.TotalDurationMs
			initialCount++
		case "bandwidth-degradation":
			degradedTotal += record.Transfer.TotalDurationMs
			degradedCount++
		}
	}
	if initialCount == 0 || degradedCount == 0 {
		t.Fatal("missing initial or bandwidth-degradation transfers")
	}
	initialAvg := initialTotal / float64(initialCount)
	degradedAvg := degradedTotal / float64(degradedCount)
	if degradedAvg <= initialAvg {
		t.Fatalf("degraded average %.2fms is not slower than initial average %.2fms", degradedAvg, initialAvg)
	}

	// The configured limit must be visible in the telemetry of the affected peer.
	var condition *DynamicCondition
	for i := range report.Conditions {
		if report.Conditions[i].Name == "bandwidth-degradation" {
			condition = &report.Conditions[i]
		}
	}
	if condition == nil || !condition.Executed {
		t.Fatalf("bandwidth condition not executed: %+v", condition)
	}
	if condition.Type != ConditionServerBandwidth {
		t.Fatalf("bandwidth condition type = %q, want %q", condition.Type, ConditionServerBandwidth)
	}
	if condition.RestoredAt.IsZero() {
		t.Fatal("bandwidth condition was never restored")
	}
	found := false
	for _, record := range recordsFor(report, "bandwidth-degradation") {
		for _, telemetry := range record.Telemetry {
			if telemetry.PeerID == condition.PeerID && telemetry.BandwidthLimitBytesPerSecond == 64*1024 {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("degraded bandwidth limit was not recorded in telemetry")
	}
}

func TestDynamicExperimentRecoveryRestoresSelectionAndScores(t *testing.T) {
	report := runTestDynamicExperiment(t, nil)

	initial := recordsFor(report, "initial")
	recovery := recordsFor(report, "recovery")
	if len(initial) == 0 || len(recovery) == 0 {
		t.Fatal("missing initial or recovery decisions")
	}
	initialPeer := initial[0].SelectedPeer

	// Every condition must have been restored after the degradation phases.
	for _, name := range []string{"selected-peer-failure", "latency-degradation", "high-packet-loss", "bandwidth-degradation", "high-cpu-load"} {
		var condition *DynamicCondition
		for i := range report.Conditions {
			if report.Conditions[i].Name == name {
				condition = &report.Conditions[i]
			}
		}
		if condition == nil {
			t.Fatalf("condition %q was not recorded", name)
		}
		if condition.RestoredAt.IsZero() {
			t.Fatalf("condition %q was never restored", name)
		}
	}

	// Recovery must select an available peer and produce successful transfers.
	for _, record := range recovery {
		if record.SelectedPeer == "" {
			t.Fatal("recovery decision selected no peer")
		}
		if record.RegistryFallback {
			t.Fatal("recovery decision fell back to the registry")
		}
		if !record.Transfer.Success {
			t.Fatalf("recovery transfer failed: %+v", record.Transfer)
		}
	}

	// The recovered target peer must be eligible again with a recorded score.
	target := ""
	for _, record := range report.Records {
		if record.Scenario == "recovery" {
			target = record.SelectedPeer
			break
		}
	}
	if target == "" {
		t.Fatal("no recovery selection to verify")
	}
	var recoveredScore *DynamicPeerScore
	for _, record := range recovery {
		for i := range record.PeerScores {
			if record.PeerScores[i].PeerID == target {
				recoveredScore = &record.PeerScores[i]
			}
		}
	}
	if recoveredScore == nil || !recoveredScore.Eligible {
		t.Fatalf("recovered peer %q is not eligible: %+v", target, recoveredScore)
	}
	// The originally selected peer should be selectable again after recovery.
	if initialPeer != target {
		for _, record := range recovery {
			for _, score := range record.PeerScores {
				if score.PeerID == initialPeer && !score.Eligible {
					t.Fatalf("initially selected peer %q still ineligible after recovery: %s", initialPeer, score.IneligibilityReason)
				}
			}
		}
	}
}

func TestDynamicExperimentLatencyDegradationIsMeasured(t *testing.T) {
	report := runTestDynamicExperiment(t, func(cfg *DynamicExperimentConfig) {
		cfg.DegradedLatency = 150 * time.Millisecond
	})

	initial := recordsFor(report, "initial")
	degraded := recordsFor(report, "latency-degradation")
	if len(initial) == 0 || len(degraded) == 0 {
		t.Fatal("missing initial or latency-degradation decisions")
	}
	target := initial[0].SelectedPeer

	var condition *DynamicCondition
	for i := range report.Conditions {
		if report.Conditions[i].Name == "latency-degradation" {
			condition = &report.Conditions[i]
		}
	}
	if condition == nil {
		t.Fatal("latency-degradation condition was not recorded")
	}
	if !condition.Executed || condition.Type != ConditionServerLatency {
		t.Fatalf("latency condition not executed as a server delay: %+v", condition)
	}
	if condition.RestoredAt.IsZero() {
		t.Fatal("latency condition was never restored")
	}

	initialRTT := peerLatency(t, initial[0], target)
	degradedRTT := peerLatency(t, degraded[0], target)
	if degradedRTT <= initialRTT+50 {
		t.Fatalf("measured latency %.2fms did not increase by the injected delay (initial %.2fms)", degradedRTT, initialRTT)
	}

	// The condition is an artificial server delay, so the label must say so.
	for _, telemetry := range degraded[0].Telemetry {
		if telemetry.LatencySource != "measured_http_health_probe" {
			t.Fatalf("latency source = %q, want a measured probe", telemetry.LatencySource)
		}
	}
}

func peerLatency(t *testing.T, record DynamicDecisionRecord, peerID string) float64 {
	t.Helper()
	for _, telemetry := range record.Telemetry {
		if telemetry.PeerID == peerID {
			return telemetry.LatencyMs
		}
	}
	t.Fatalf("peer %s missing from recorded telemetry", peerID)
	return 0
}

func TestDynamicExperimentLabelsSimulatedConditions(t *testing.T) {
	report := runTestDynamicExperiment(t, nil)

	wantTypes := map[string]DynamicConditionType{
		"initial":               ConditionInitial,
		"selected-peer-failure": ConditionMeasuredFailure,
		"latency-degradation":   ConditionServerLatency,
		"high-packet-loss":      ConditionSimulatedPacket,
		"bandwidth-degradation": ConditionServerBandwidth,
		"high-cpu-load":         ConditionLocalCPU,
		"recovery":              ConditionRecovery,
	}
	seen := make(map[string]bool)
	for _, condition := range report.Conditions {
		want, ok := wantTypes[condition.Name]
		if !ok {
			continue
		}
		if condition.Type != want {
			t.Fatalf("condition %q type = %q, want %q", condition.Name, condition.Type, want)
		}
		seen[condition.Name] = true
	}
	for name := range wantTypes {
		if !seen[name] {
			t.Fatalf("condition %q was not recorded", name)
		}
	}

	// Simulated inputs must never be presented as measured.
	for _, record := range report.Records {
		for _, telemetry := range record.Telemetry {
			if telemetry.CPUSource != "configured_experiment_input" {
				t.Fatalf("peer %s cpu source = %q, want configured_experiment_input", telemetry.PeerID, telemetry.CPUSource)
			}
			if telemetry.LatencySource != "measured_http_health_probe" {
				t.Fatalf("peer %s latency source = %q, want measured_http_health_probe", telemetry.PeerID, telemetry.LatencySource)
			}
			if telemetry.PacketLossSource != "simulated_experiment_input" {
				t.Fatalf("peer %s packet loss source = %q, want simulated_experiment_input", telemetry.PeerID, telemetry.PacketLossSource)
			}
		}
	}
}

func TestDynamicExperimentTCNetemModeDoesNotApplyImpairment(t *testing.T) {
	report := runTestDynamicExperiment(t, func(cfg *DynamicExperimentConfig) {
		cfg.NetworkMode = "tc-netem"
	})

	for _, condition := range report.Conditions {
		if condition.Name != "high-packet-loss" {
			continue
		}
		if condition.Executed {
			t.Fatal("tc-netem mode must not auto-apply impairment")
		}
		if !strings.Contains(condition.ExecutionNote, "tc/netem") {
			t.Fatalf("tc-netem condition note = %q, want an explicit tc/netem note", condition.ExecutionNote)
		}
	}
	// No simulated packet loss may leak into the run in this mode.
	for _, record := range report.Records {
		if record.Scenario != "high-packet-loss" {
			continue
		}
		for _, telemetry := range record.Telemetry {
			if telemetry.PacketLossPercent != 0 {
				t.Fatalf("peer %s packet loss = %v in tc-netem mode, want 0", telemetry.PeerID, telemetry.PacketLossPercent)
			}
		}
	}
}

func TestDynamicExperimentRunsAllRequiredScenarios(t *testing.T) {
	report := runTestDynamicExperiment(t, nil)

	want := []string{
		"initial",
		"initial-baseline-first",
		"initial-baseline-random",
		"selected-peer-failure",
		"latency-degradation",
		"high-packet-loss",
		"bandwidth-degradation",
		"high-cpu-load",
		"recovery",
	}
	got := make(map[string]bool, len(report.Scenarios))
	for _, scenario := range report.Scenarios {
		got[scenario.Name] = true
		if scenario.DecisionCount == 0 {
			t.Fatalf("scenario %q recorded no decisions", scenario.Name)
		}
	}
	for _, name := range want {
		if !got[name] {
			t.Fatalf("scenario %q missing from report", name)
		}
	}

	// Baseline strategies must be recorded for comparison.
	var sawFirst, sawRandom bool
	for _, record := range report.Records {
		if record.SelectionMethod == BaselineFirst {
			sawFirst = true
		}
		if record.SelectionMethod == BaselineRandom {
			sawRandom = true
		}
	}
	if !sawFirst || !sawRandom {
		t.Fatal("baseline-first and baseline-random measurements were not both recorded")
	}
}

func TestDynamicExperimentValidatesConfiguration(t *testing.T) {
	cfg := DefaultDynamicExperimentConfig()
	cfg.ImageFile = ""
	if _, err := RunDynamicExperiment(context.Background(), cfg); err == nil {
		t.Fatal("expected an error for a missing image file")
	}

	cfg = DefaultDynamicExperimentConfig()
	cfg.PeerCount = 2
	if _, err := RunDynamicExperiment(context.Background(), cfg); err == nil {
		t.Fatal("expected an error for an unsupported peer count")
	}

	cfg = DefaultDynamicExperimentConfig()
	cfg.NetworkMode = "silently-drop-packets"
	if _, err := RunDynamicExperiment(context.Background(), cfg); err == nil {
		t.Fatal("expected an error for an unknown network mode")
	}
}

func TestWriteDynamicReportsHandlesEmptyRecords(t *testing.T) {
	dir := t.TempDir()
	jsonPath := filepath.Join(dir, "nested", "empty.json")
	csvPath := filepath.Join(dir, "nested", "empty.csv")
	if err := WriteDynamicJSONReport(jsonPath, DynamicExperimentReport{ExperimentID: "empty"}); err != nil {
		t.Fatalf("WriteDynamicJSONReport() error = %v", err)
	}
	if err := WriteDynamicCSVReport(csvPath, nil); err != nil {
		t.Fatalf("WriteDynamicCSVReport() error = %v", err)
	}
	raw, err := os.ReadFile(csvPath)
	if err != nil {
		t.Fatalf("read CSV: %v", err)
	}
	rows, err := csv.NewReader(strings.NewReader(string(raw))).ReadAll()
	if err != nil {
		t.Fatalf("CSV not valid: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("empty CSV rows = %d, want header only", len(rows))
	}
}

func TestTokenBucketSatisfiesRequestsLargerThanBurst(t *testing.T) {
	// A chunk can be larger than the burst allowance, for example when the
	// configured rate is below the stream chunk size. The limiter must carry
	// the remaining deficit forward instead of waiting forever for more tokens
	// than the burst cap can ever hold.
	bucket := newTokenBucket(32 * 1024)
	if bucket.burst >= streamChunkSize {
		t.Fatalf("burst = %v, want it below the chunk size for this test", bucket.burst)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	start := time.Now()
	if err := bucket.wait(ctx, streamChunkSize); err != nil {
		t.Fatalf("wait() for a chunk larger than the burst cap failed: %v", err)
	}
	elapsed := time.Since(start)
	// 64 KiB at 32 KiB/s cannot be instant, so the deficit must have been waited out.
	if elapsed < 10*time.Millisecond {
		t.Fatalf("wait() returned after %v, expected the rate limit to delay it", elapsed)
	}
	if elapsed > 15*time.Second {
		t.Fatalf("wait() took %v, far longer than the configured rate implies", elapsed)
	}
}

func TestTokenBucketRespectsContextCancellation(t *testing.T) {
	bucket := newTokenBucket(1) // one byte per second
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	if err := bucket.wait(ctx, streamChunkSize); err == nil {
		t.Fatal("expected wait() to fail once the context expired")
	}
}

func TestTokenBucketZeroRateIsUnlimited(t *testing.T) {
	bucket := newTokenBucket(0)
	start := time.Now()
	for i := 0; i < 100; i++ {
		if err := bucket.wait(context.Background(), streamChunkSize); err != nil {
			t.Fatalf("wait() error = %v", err)
		}
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("unlimited bucket took %v, expected no throttling", elapsed)
	}
	var nilBucket *tokenBucket
	if err := nilBucket.wait(context.Background(), 1024); err != nil {
		t.Fatalf("nil bucket wait() error = %v", err)
	}
}

func TestServerRuntimeCapacityAndLimitsAreReported(t *testing.T) {
	imagePath, _ := writeTestImage(t, 128*1024)
	server := startTestServer(t, imagePath, 2)

	if got := server.MaxConcurrentTransfers(); got != 2 {
		t.Fatalf("MaxConcurrentTransfers() = %d, want 2", got)
	}
	server.SetResponseDelay(25 * time.Millisecond)
	if got := server.ResponseDelay(); got != 25*time.Millisecond {
		t.Fatalf("ResponseDelay() = %v, want 25ms", got)
	}
	if got := server.BandwidthBytesPerSecond(); got != 0 {
		t.Fatalf("BandwidthBytesPerSecond() = %d, want 0 for an unlimited server", got)
	}
	server.SetBandwidthBytesPerSecond(128 * 1024)
	if got := server.BandwidthBytesPerSecond(); got != 128*1024 {
		t.Fatalf("BandwidthBytesPerSecond() = %d, want %d", got, 128*1024)
	}
	if err := server.SetMaxConcurrentTransfers(5); err != nil {
		t.Fatalf("SetMaxConcurrentTransfers() error = %v", err)
	}
	if got := server.MaxConcurrentTransfers(); got != 5 {
		t.Fatalf("MaxConcurrentTransfers() = %d, want 5", got)
	}
	if err := server.SetMaxConcurrentTransfers(0); err == nil {
		t.Fatal("expected an error for a non-positive capacity")
	}
	server.SetResponseDelay(0)
	server.SetBandwidthBytesPerSecond(0)
}

func TestServerResponseDelayAndBandwidthAreConfigurable(t *testing.T) {
	imagePath, _ := writeTestImage(t, 128*1024)
	server := startTestServer(t, imagePath, 2)

	// A server-side delay must be observable in a real round trip.
	server.SetResponseDelay(40 * time.Millisecond)
	rtt, err := ProbeRTT(context.Background(), server.URL())
	if err != nil {
		t.Fatalf("ProbeRTT() error = %v", err)
	}
	if rtt < 40*time.Millisecond {
		t.Fatalf("probe round trip = %v, want at least 40ms", rtt)
	}
	server.SetResponseDelay(0)

	// An enabled rate limit must slow a real transfer down.
	downloader := NewDownloader(30 * time.Second)
	downloader.ExpectedSHA256 = server.ImageSHA256()
	unlimited := downloader.Download(context.Background(), server.Name(), server.URL())
	if !unlimited.Success {
		t.Fatalf("unlimited download failed: %+v", unlimited)
	}
	server.SetBandwidthBytesPerSecond(64 * 1024)
	limited := downloader.Download(context.Background(), server.Name(), server.URL())
	if !limited.Success {
		t.Fatalf("limited download failed: %+v", limited)
	}
	if limited.DurationMs <= unlimited.DurationMs {
		t.Fatalf("limited duration %.2fms is not slower than unlimited %.2fms", limited.DurationMs, unlimited.DurationMs)
	}
	server.SetBandwidthBytesPerSecond(0)
}

func TestLoadControllerStopsCleanly(t *testing.T) {
	controller := StartCPULoad(2)
	Wait(20*time.Millisecond, nil)
	done := make(chan struct{})
	go func() {
		controller.Stop()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("LoadController.Stop() did not return")
	}
	// Stop must be idempotent.
	controller.Stop()
	var nilController *LoadController
	nilController.Stop()
}
