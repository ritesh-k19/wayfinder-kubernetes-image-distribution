package bench

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"wayfinder/internal/transfer"
)

// normalizeConfig validates the configuration and applies defaults, so the
// runner and the result files always describe the same experiment.
func normalizeConfig(cfg Config) (Config, error) {
	if cfg.ImageFile == "" {
		return Config{}, fmt.Errorf("image file is required")
	}
	if _, err := os.Stat(cfg.ImageFile); err != nil {
		return Config{}, fmt.Errorf("image file is not readable: %w", err)
	}
	if cfg.ExperimentID == "" {
		cfg.ExperimentID = "benchmark-local"
	}
	if cfg.PeerCount < 2 {
		return Config{}, fmt.Errorf("peer count must be at least 2, got %d", cfg.PeerCount)
	}
	if cfg.Requests <= 0 {
		return Config{}, fmt.Errorf("requests must be positive, got %d", cfg.Requests)
	}
	if cfg.Concurrency <= 0 {
		return Config{}, fmt.Errorf("concurrency must be positive, got %d", cfg.Concurrency)
	}
	if cfg.RequestTimeout <= 0 {
		cfg.RequestTimeout = 60 * time.Second
	}
	if cfg.SettleDelay < 0 {
		return Config{}, fmt.Errorf("settle delay must not be negative")
	}
	if cfg.BaselineCPU < 0 || cfg.BaselineCPU > 100 || cfg.BaselineMemory < 0 || cfg.BaselineMemory > 100 {
		return Config{}, fmt.Errorf("baseline CPU and memory must be between 0 and 100")
	}
	if cfg.OverloadedCPU < 0 || cfg.OverloadedCPU > 100 || cfg.OverloadedMemory < 0 || cfg.OverloadedMemory > 100 {
		return Config{}, fmt.Errorf("overloaded CPU and memory must be between 0 and 100")
	}
	if cfg.DegradedPacketLoss < 0 || cfg.DegradedPacketLoss > 100 {
		return Config{}, fmt.Errorf("degraded packet loss must be between 0 and 100")
	}
	if cfg.DegradedBandwidth <= 0 {
		return Config{}, fmt.Errorf("degraded bandwidth must be positive")
	}
	if cfg.OverloadedMaxConc <= 0 {
		cfg.OverloadedMaxConc = 1
	}
	if cfg.MaxConcurrent <= 0 {
		cfg.MaxConcurrent = 4
	}
	if cfg.NetworkMode == "" {
		cfg.NetworkMode = "simulated"
	}
	if cfg.NetworkMode != "simulated" && cfg.NetworkMode != "tc-netem" {
		return Config{}, fmt.Errorf("network mode must be simulated or tc-netem, got %q", cfg.NetworkMode)
	}
	if len(cfg.Strategies) == 0 {
		cfg.Strategies = []transfer.Strategy{transfer.BaselineFirst, transfer.Wayfinder}
	}
	for _, strategy := range cfg.Strategies {
		switch strategy {
		case transfer.BaselineFirst, transfer.BaselineRandom, transfer.Wayfinder:
		default:
			return Config{}, fmt.Errorf("unknown strategy %q", strategy)
		}
	}
	if len(cfg.Scenarios) == 0 {
		cfg.Scenarios = AllScenarios()
	}
	for _, name := range cfg.Scenarios {
		if _, ok := scenarioSpecs[name]; !ok {
			return Config{}, fmt.Errorf("unknown scenario %q", name)
		}
	}
	if cfg.OutputJSON == "" {
		cfg.OutputJSON = filepath.Join("results", "benchmark.json")
	}
	if cfg.OutputCSV == "" {
		cfg.OutputCSV = filepath.Join("results", "benchmark.csv")
	}
	return cfg, nil
}

func writeJSON(path string, report Report) error {
	if path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create benchmark report directory: %w", err)
	}
	file, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("create benchmark JSON report: %w", err)
	}
	defer file.Close()
	encoder := json.NewEncoder(file)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(report); err != nil {
		return fmt.Errorf("write benchmark JSON report: %w", err)
	}
	return nil
}

// csvHeader is the flattened schema of results/benchmark.csv: one row per
// measured request.
var csvHeader = []string{
	"timestamp",
	"experiment_id",
	"scenario",
	"condition_kind",
	"condition_source",
	"strategy",
	"request_id",
	"image",
	"image_size_bytes",
	"image_sha256",
	"requests_per_strategy",
	"concurrency",
	"selected_peer",
	"attempt_peer",
	"fallback",
	"registry_fallback",
	"success",
	"duration_ms",
	"attempt_duration_ms",
	"attempt_success",
	"bytes_transferred",
	"attempts",
	"failed_attempts",
	"failure_reason",
	// Decision evidence captured from the executor's DecisionObserver. These
	// are appended so every pre-existing column keeps its position.
	"selected_score",
	"selection_reason",
	"candidate_scores_json",
}

func writeCSV(path string, rows []DecisionRecord) error {
	if path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create benchmark CSV directory: %w", err)
	}
	file, err := os.Create(path)
	if err != nil {
		return fmt.Errorf("create benchmark CSV report: %w", err)
	}
	defer file.Close()

	writer := csv.NewWriter(file)
	if err := writer.Write(csvHeader); err != nil {
		return fmt.Errorf("write benchmark CSV header: %w", err)
	}
	for _, row := range rows {
		spec := scenarioSpecs[row.Scenario]
		record := []string{
			row.Timestamp.UTC().Format(time.RFC3339Nano),
			row.ExperimentID,
			row.Scenario,
			string(row.ConditionKind),
			spec.Source,
			row.Strategy,
			row.RequestID,
			row.Image,
			strconv.FormatInt(row.ImageSizeBytes, 10),
			row.ImageSHA256,
			strconv.Itoa(row.Requests),
			strconv.Itoa(row.Concurrency),
			row.SelectedPeer,
			row.Peer,
			strconv.FormatBool(row.Fallback),
			strconv.FormatBool(row.RegistryFallback),
			strconv.FormatBool(row.Success),
			strconv.FormatFloat(row.DurationMs, 'f', 3, 64),
			strconv.FormatFloat(row.AttemptDurationMs, 'f', 3, 64),
			strconv.FormatBool(row.AttemptSuccess),
			strconv.FormatInt(row.BytesTransferred, 10),
			strconv.Itoa(row.Attempts),
			strconv.Itoa(row.FailedAttempts),
			row.FailureReason,
			strconv.FormatFloat(row.SelectedScore, 'f', 6, 64),
			row.SelectionReason,
			row.CandidateScoresJSON,
		}
		if err := writer.Write(record); err != nil {
			return fmt.Errorf("write benchmark CSV row: %w", err)
		}
	}
	writer.Flush()
	if err := writer.Error(); err != nil {
		return fmt.Errorf("flush benchmark CSV report: %w", err)
	}
	return nil
}
