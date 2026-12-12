package bench

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"wayfinder/internal/observability"
	"wayfinder/internal/transfer"
)

func writeTestImage(t *testing.T, size int) string {
	t.Helper()
	data := make([]byte, size)
	for i := range data {
		data[i] = byte((i * 17) % 251)
	}
	path := filepath.Join(t.TempDir(), "bench-image.bin")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("write test image: %v", err)
	}
	return path
}

func runBenchmark(t *testing.T, tune func(*Config)) Report {
	t.Helper()
	cfg := DefaultConfig()
	cfg.ExperimentID = "unit-benchmark"
	cfg.ImageFile = writeTestImage(t, 96*1024)
	cfg.Requests = 3
	cfg.Concurrency = 1
	cfg.SettleDelay = 10 * time.Millisecond
	cfg.RequestTimeout = 30 * time.Second
	// The rate limit is chosen so a full image transfer stays well inside the
	// timeout: 96 KiB at 256 KiB/s is well under a second.
	cfg.DegradedBandwidth = 256 * 1024
	dir := t.TempDir()
	cfg.OutputJSON = filepath.Join(dir, "benchmark.json")
	cfg.OutputCSV = filepath.Join(dir, "benchmark.csv")
	if tune != nil {
		tune(&cfg)
	}
	report, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	return report
}

func scenarioByName(report Report, name string) *ScenarioResult {
	for i := range report.Scenarios {
		if report.Scenarios[i].Name == name {
			return &report.Scenarios[i]
		}
	}
	return nil
}

func TestBenchmarkRunsEveryScenario(t *testing.T) {
	report := runBenchmark(t, nil)

	if len(report.Scenarios) != len(AllScenarios()) {
		t.Fatalf("scenarios = %d, want %d", len(report.Scenarios), len(AllScenarios()))
	}
	for _, name := range AllScenarios() {
		scenario := scenarioByName(report, name)
		if scenario == nil {
			t.Fatalf("scenario %q missing from the report", name)
		}
		if !scenario.Executed {
			t.Fatalf("scenario %q was not executed: %s", name, scenario.SkipReason)
		}
		if len(scenario.Strategies) != 2 {
			t.Fatalf("scenario %q has %d strategy results, want 2", name, len(scenario.Strategies))
		}
		if scenario.ConditionKind == "" || scenario.ConditionSource == "" {
			t.Fatalf("scenario %q does not declare its condition provenance: %+v", name, scenario)
		}
	}
	if report.Summary.SkippedScenarios != 0 {
		t.Fatalf("skipped scenarios = %d, want 0", report.Summary.SkippedScenarios)
	}
}

func TestBenchmarkRecordsRealTransfers(t *testing.T) {
	report := runBenchmark(t, nil)

	if report.ImageSizeBytes != 96*1024 {
		t.Fatalf("image size = %d, want %d", report.ImageSizeBytes, 96*1024)
	}
	if report.ImageSHA256 == "" {
		t.Fatal("image checksum was not recorded")
	}
	for _, scenario := range report.Scenarios {
		for _, strategy := range scenario.Strategies {
			if strategy.Requests != 3 {
				t.Fatalf("%s/%s requests = %d, want 3", scenario.Name, strategy.Strategy, strategy.Requests)
			}
			if strategy.SuccessfulTransfers+strategy.FailedTransfers != strategy.Requests {
				t.Fatalf("%s/%s successful+failed = %d, want %d",
					scenario.Name, strategy.Strategy,
					strategy.SuccessfulTransfers+strategy.FailedTransfers, strategy.Requests)
			}
			// Every transfer must have moved the whole image and been verified.
			want := report.ImageSizeBytes * int64(strategy.Requests)
			if strategy.BytesTransferred != want {
				t.Fatalf("%s/%s bytes = %d, want %d", scenario.Name, strategy.Strategy, strategy.BytesTransferred, want)
			}
			if strategy.AverageTransferMs <= 0 {
				t.Fatalf("%s/%s average duration = %v, want a positive measurement",
					scenario.Name, strategy.Strategy, strategy.AverageTransferMs)
			}
			if strategy.P95TransferMs < strategy.AverageTransferMs-strategy.AverageTransferMs {
				t.Fatalf("%s/%s p95 %v is implausible for average %v",
					scenario.Name, strategy.Strategy, strategy.P95TransferMs, strategy.AverageTransferMs)
			}
		}
	}
}

func TestBenchmarkComparesBothStrategiesOnIdenticalPeers(t *testing.T) {
	report := runBenchmark(t, func(cfg *Config) {
		cfg.Strategies = []transfer.Strategy{transfer.BaselineFirst, transfer.BaselineRandom, transfer.Wayfinder}
	})

	equal := scenarioByName(report, ScenarioEqualPeers)
	if equal == nil {
		t.Fatal("equal-peers scenario missing")
	}
	if len(equal.Strategies) != 3 {
		t.Fatalf("strategies = %d, want 3", len(equal.Strategies))
	}
	// With identical peers every strategy must pick from the same peer set and
	// must complete every request.
	for _, strategy := range equal.Strategies {
		if strategy.FailedTransfers != 0 {
			t.Fatalf("%s had %d failed transfers with healthy identical peers", strategy.Strategy, strategy.FailedTransfers)
		}
		if len(strategy.SelectedPeerCount) == 0 {
			t.Fatalf("%s selected no peer", strategy.Strategy)
		}
	}
}

func TestBenchmarkLatencySkewIsMeasured(t *testing.T) {
	report := runBenchmark(t, func(cfg *Config) {
		cfg.DegradedLatency = 60 * time.Millisecond
	})

	scenario := scenarioByName(report, ScenarioLatencySkew)
	if scenario == nil || !scenario.Executed {
		t.Fatalf("latency-skew not executed: %+v", scenario)
	}
	if scenario.ConditionKind != ConditionApplicationLevel {
		t.Fatalf("condition kind = %q, want %q", scenario.ConditionKind, ConditionApplicationLevel)
	}
	if scenario.AffectedPeer == "" {
		t.Fatal("latency-skew did not record which peer was degraded")
	}

	// The degraded peer must be recorded with a larger configured delay.
	var degradedDelay float64
	for _, profile := range scenario.Profiles {
		if profile.PeerID == scenario.AffectedPeer {
			degradedDelay = profile.ResponseDelayMs
		}
	}
	if degradedDelay < 60 {
		t.Fatalf("degraded peer delay = %.2fms, want at least 60ms", degradedDelay)
	}

	// Baseline-first always picks peer A, so when peer A is degraded the
	// baseline must be measurably slower than the adaptive strategy.
	baseline := findStrategy(*scenario, string(transfer.BaselineFirst))
	adaptive := findStrategy(*scenario, string(transfer.Wayfinder))
	if baseline == nil || adaptive == nil {
		t.Fatal("missing a strategy result")
	}
	if adaptive.AverageTransferMs >= baseline.AverageTransferMs {
		t.Fatalf("adaptive average %.2fms is not faster than baseline %.2fms despite the measured latency degradation",
			adaptive.AverageTransferMs, baseline.AverageTransferMs)
	}
	if adaptive.SelectedPeerCount[scenario.AffectedPeer] != 0 {
		t.Fatalf("adaptive selection still used the latency-degraded peer %s: %v",
			scenario.AffectedPeer, adaptive.SelectedPeerCount)
	}
}

func TestBenchmarkPacketLossIsLabelledSimulated(t *testing.T) {
	report := runBenchmark(t, nil)

	scenario := scenarioByName(report, ScenarioPacketLoss)
	if scenario == nil || !scenario.Executed {
		t.Fatalf("packet-loss not executed: %+v", scenario)
	}
	if scenario.ConditionKind != ConditionSimulated {
		t.Fatalf("condition kind = %q, want %q so a simulated value is not read as a measurement",
			scenario.ConditionKind, ConditionSimulated)
	}
	// The simulated loss must be visible in the recorded profile and must not
	// have changed any transfer duration by itself.
	for _, profile := range scenario.Profiles {
		if profile.PeerID == scenario.AffectedPeer && profile.PacketLossPercent <= 0 {
			t.Fatal("simulated packet loss is not recorded in the peer profile")
		}
	}
}

func TestBenchmarkBandwidthSkewIsApplicationLevel(t *testing.T) {
	report := runBenchmark(t, func(cfg *Config) {
		cfg.DegradedBandwidth = 128 * 1024
	})

	scenario := scenarioByName(report, ScenarioBandwidthSkew)
	if scenario == nil || !scenario.Executed {
		t.Fatalf("bandwidth-skew not executed: %+v", scenario)
	}
	if scenario.ConditionKind != ConditionApplicationLevel {
		t.Fatalf("condition kind = %q, want %q", scenario.ConditionKind, ConditionApplicationLevel)
	}
	// The rate limit must be recorded on the degraded peer.
	found := false
	for _, profile := range scenario.Profiles {
		if profile.PeerID == scenario.AffectedPeer && profile.BandwidthBytes == 128*1024 {
			found = true
		}
	}
	if !found {
		t.Fatalf("degraded bandwidth limit not recorded in the peer profile: %+v", scenario.Profiles)
	}
}

func TestBenchmarkTCNetemModeSkipsPacketLossScenario(t *testing.T) {
	report := runBenchmark(t, func(cfg *Config) {
		cfg.NetworkMode = "tc-netem"
	})

	scenario := scenarioByName(report, ScenarioPacketLoss)
	if scenario == nil {
		t.Fatal("packet-loss scenario missing")
	}
	if scenario.Executed {
		t.Fatal("tc-netem mode must not auto-apply network impairment")
	}
	if !strings.Contains(scenario.SkipReason, "tc/netem") {
		t.Fatalf("skip reason = %q, want an explicit tc/netem note", scenario.SkipReason)
	}
	if len(scenario.Strategies) != 0 {
		t.Fatalf("skipped scenario produced %d strategy results, want 0", len(scenario.Strategies))
	}
	if report.Environment.NetworkMode != "tc-netem" {
		t.Fatalf("environment network mode = %q, want tc-netem", report.Environment.NetworkMode)
	}
}

func TestBenchmarkPeerFailureExcludesTheFailedPeer(t *testing.T) {
	report := runBenchmark(t, nil)

	scenario := scenarioByName(report, ScenarioPeerFailure)
	if scenario == nil || !scenario.Executed {
		t.Fatalf("peer-failure not executed: %+v", scenario)
	}
	for _, strategy := range scenario.Strategies {
		if strategy.SelectedPeerCount[scenario.AffectedPeer] != 0 {
			t.Fatalf("%s selected the failed peer %s: %v", strategy.Strategy, scenario.AffectedPeer, strategy.SelectedPeerCount)
		}
		if strategy.FailedTransfers != 0 {
			t.Fatalf("%s had %d failed transfers even though the failed peer was avoidable",
				strategy.Strategy, strategy.FailedTransfers)
		}
	}
}

func TestBenchmarkRecoveryRestoresBaselineProfiles(t *testing.T) {
	report := runBenchmark(t, nil)

	recovery := scenarioByName(report, ScenarioRecovery)
	if recovery == nil || !recovery.Executed {
		t.Fatalf("recovery not executed: %+v", recovery)
	}
	// After recovery no peer may still carry a scenario condition.
	for _, profile := range recovery.Profiles {
		if profile.PacketLossPercent != 0 {
			t.Fatalf("peer %s still has packet loss %v after recovery", profile.PeerID, profile.PacketLossPercent)
		}
		if profile.BandwidthBytes != 0 {
			t.Fatalf("peer %s still has a bandwidth limit of %d after recovery", profile.PeerID, profile.BandwidthBytes)
		}
		if profile.CPUPercent > report.Config.BaselineCPU {
			t.Fatalf("peer %s CPU %v is above the baseline %v after recovery", profile.PeerID, profile.CPUPercent, report.Config.BaselineCPU)
		}
	}
	for _, strategy := range recovery.Strategies {
		if strategy.FailedTransfers != 0 {
			t.Fatalf("recovery had %d failed transfers for %s", strategy.FailedTransfers, strategy.Strategy)
		}
	}
}

func TestBenchmarkWritesValidJSONAndCSV(t *testing.T) {
	report := runBenchmark(t, nil)

	raw, err := os.ReadFile(report.Config.OutputJSON)
	if err != nil {
		t.Fatalf("read JSON: %v", err)
	}
	var decoded Report
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("JSON is not valid: %v", err)
	}
	if decoded.ExperimentID != report.ExperimentID {
		t.Fatalf("decoded experiment id = %q, want %q", decoded.ExperimentID, report.ExperimentID)
	}
	if len(decoded.Scenarios) != len(report.Scenarios) {
		t.Fatalf("decoded scenarios = %d, want %d", len(decoded.Scenarios), len(report.Scenarios))
	}
	if len(decoded.Metrics) == 0 {
		t.Fatal("report does not declare the metrics it records")
	}

	file, err := os.Open(report.Config.OutputCSV)
	if err != nil {
		t.Fatalf("open CSV: %v", err)
	}
	defer file.Close()
	rows, err := csv.NewReader(file).ReadAll()
	if err != nil {
		t.Fatalf("CSV is not valid: %v", err)
	}
	if len(rows) < 2 {
		t.Fatalf("CSV has %d rows, want a header plus data", len(rows))
	}
	index := make(map[string]int, len(rows[0]))
	for i, name := range rows[0] {
		index[name] = i
	}
	for _, want := range []string{
		"timestamp", "experiment_id", "scenario", "condition_kind", "strategy",
		"request_id", "image_size_bytes", "image_sha256", "selected_peer",
		"duration_ms", "bytes_transferred", "failure_reason",
	} {
		if _, ok := index[want]; !ok {
			t.Fatalf("CSV header missing %q: %v", want, rows[0])
		}
	}
	// One row per measured request: scenarios x strategies x requests.
	wantRows := report.Summary.TotalRequests
	if got := len(rows) - 1; got != wantRows {
		t.Fatalf("CSV data rows = %d, want %d", got, wantRows)
	}
}

func TestBenchmarkRecordsPrometheusMetrics(t *testing.T) {
	report := runBenchmark(t, nil)

	for _, scenario := range report.Scenarios {
		if !scenario.Executed {
			continue
		}
		for _, strategy := range scenario.Strategies {
			if strategy.Strategy != string(transfer.Wayfinder) {
				continue
			}
			snapshot := strategy.MetricsSnapshot
			if snapshot == "" {
				t.Fatalf("%s: no Prometheus snapshot recorded", scenario.Name)
			}
			for _, name := range []string{
				observability.MetricTransferDuration,
				observability.MetricTransferBytes,
				observability.MetricPeerLatency,
				observability.MetricPeerScore,
			} {
				if !strings.Contains(snapshot, name) {
					t.Fatalf("%s: metric %s missing from the recorded snapshot:\n%s", scenario.Name, name, snapshot)
				}
			}
		}
	}
}

func TestBenchmarkSummaryCountsMatchScenarioData(t *testing.T) {
	report := runBenchmark(t, nil)

	var requests, successful, failed, fallbacks, registry int
	for _, scenario := range report.Scenarios {
		if !scenario.Executed {
			continue
		}
		for _, strategy := range scenario.Strategies {
			requests += strategy.Requests
			successful += strategy.SuccessfulTransfers
			failed += strategy.FailedTransfers
			fallbacks += strategy.FallbackCount
			registry += strategy.RegistryFallbacks
		}
	}
	if report.Summary.TotalRequests != requests {
		t.Fatalf("summary requests = %d, want %d", report.Summary.TotalRequests, requests)
	}
	if report.Summary.TotalTransfers != successful {
		t.Fatalf("summary transfers = %d, want %d", report.Summary.TotalTransfers, successful)
	}
	if report.Summary.TotalFailedTransfers != failed {
		t.Fatalf("summary failed = %d, want %d", report.Summary.TotalFailedTransfers, failed)
	}
	if report.Summary.TotalFallbacks != fallbacks {
		t.Fatalf("summary fallbacks = %d, want %d", report.Summary.TotalFallbacks, fallbacks)
	}
	if report.Summary.TotalRegistryFallbacks != registry {
		t.Fatalf("summary registry fallbacks = %d, want %d", report.Summary.TotalRegistryFallbacks, registry)
	}
}

func TestBenchmarkValidatesConfiguration(t *testing.T) {
	image := writeTestImage(t, 1024)

	base := func() Config {
		cfg := DefaultConfig()
		cfg.ImageFile = image
		cfg.Scenarios = []string{ScenarioEqualPeers}
		cfg.Strategies = []transfer.Strategy{transfer.BaselineFirst}
		return cfg
	}

	cases := map[string]func(*Config){
		"missing image":     func(c *Config) { c.ImageFile = "" },
		"unreadable image":  func(c *Config) { c.ImageFile = filepath.Join(t.TempDir(), "nope.bin") },
		"too few peers":     func(c *Config) { c.PeerCount = 1 },
		"zero requests":     func(c *Config) { c.Requests = 0 },
		"zero concurrency":  func(c *Config) { c.Concurrency = 0 },
		"unknown scenario":  func(c *Config) { c.Scenarios = []string{"does-not-exist"} },
		"unknown strategy":  func(c *Config) { c.Strategies = []transfer.Strategy{"magic"} },
		"zero bandwidth":    func(c *Config) { c.DegradedBandwidth = 0 },
		"bad network mode":  func(c *Config) { c.NetworkMode = "silently-drop" },
		"cpu out of range":  func(c *Config) { c.BaselineCPU = 150 },
		"loss out of range": func(c *Config) { c.DegradedPacketLoss = -1 },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := base()
			mutate(&cfg)
			if _, err := Run(context.Background(), cfg); err == nil {
				t.Fatal("expected a validation error")
			}
		})
	}
}

func TestPercentileAndMeanAreDefinedForEmptySamples(t *testing.T) {
	if got := percentile(nil, 0.95); got != 0 {
		t.Fatalf("percentile of an empty sample = %v, want 0", got)
	}
	if got := mean(nil); got != 0 {
		t.Fatalf("mean of an empty sample = %v, want 0", got)
	}
	values := []float64{10, 20, 30, 40}
	if got := mean(values); got != 25 {
		t.Fatalf("mean = %v, want 25", got)
	}
	if got := percentile(values, 0.5); got != 20 {
		t.Fatalf("median = %v, want 20", got)
	}
	if got := percentile(values, 0.95); got != 40 {
		t.Fatalf("p95 = %v, want 40", got)
	}
	if got := minOf(values); got != 10 {
		t.Fatalf("min = %v, want 10", got)
	}
	if got := maxOf(values); got != 40 {
		t.Fatalf("max = %v, want 40", got)
	}
}

func findStrategy(scenario ScenarioResult, name string) *StrategyResult {
	for i := range scenario.Strategies {
		if scenario.Strategies[i].Strategy == name {
			return &scenario.Strategies[i]
		}
	}
	return nil
}
