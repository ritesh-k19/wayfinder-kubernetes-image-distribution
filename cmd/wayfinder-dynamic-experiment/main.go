package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"sort"
	"syscall"
	"time"

	"wayfinder/internal/transfer"
)

func main() {
	cfg := transfer.DefaultDynamicExperimentConfig()
	flag.StringVar(&cfg.ExperimentID, "experiment-id", "dynamic-local", "experiment identifier recorded in every result row")
	flag.StringVar(&cfg.ImageFile, "image", "test-image.bin", "test image file served by every peer")
	flag.StringVar(&cfg.ConfigPath, "config", "config.example.json", "scoring configuration file")
	flag.IntVar(&cfg.PeerCount, "peers", 3, "number of in-process HTTP peers (3 or 4)")
	flag.IntVar(&cfg.RequestsPerScenario, "requests", 3, "measured transfers per scenario")
	flag.IntVar(&cfg.Concurrency, "concurrency", 2, "concurrent workers per scenario")
	flag.DurationVar(&cfg.TelemetryInterval, "telemetry-interval", 100*time.Millisecond, "pause between telemetry refreshes")
	flag.DurationVar(&cfg.ScenarioDuration, "scenario-duration", 200*time.Millisecond, "wait after a condition is applied or restored")
	flag.DurationVar(&cfg.RequestTimeout, "timeout", 30*time.Second, "per-transfer timeout")
	flag.Int64Var(&cfg.Seed, "seed", 1, "random seed for baseline-random selection")
	flag.StringVar(&cfg.NetworkMode, "network-mode", "simulated", "simulated (default) or tc-netem; tc-netem never applies impairment automatically")
	flag.StringVar(&cfg.OutputJSON, "json", "results/dynamic-experiment.json", "JSON report path; empty disables")
	flag.StringVar(&cfg.OutputCSV, "csv", "results/dynamic-experiment.csv", "CSV report path; empty disables")
	flag.DurationVar(&cfg.InitialLatencyBase, "initial-latency-base", 2*time.Millisecond, "peer A server response delay")
	flag.DurationVar(&cfg.InitialLatencyStep, "initial-latency-step", 8*time.Millisecond, "added server response delay per peer index")
	flag.Float64Var(&cfg.InitialCPUPercent, "initial-cpu-percent", 12, "low-load peer CPU input")
	flag.Float64Var(&cfg.InitialMemoryPercent, "initial-memory-percent", 18, "low-load peer memory input")
	flag.Float64Var(&cfg.MediumCPUPercent, "medium-cpu-percent", 45, "medium-load peer CPU input")
	flag.Float64Var(&cfg.MediumMemoryPercent, "medium-memory-percent", 55, "medium-load peer memory input")
	flag.DurationVar(&cfg.DegradedLatency, "degraded-latency", 120*time.Millisecond, "recorded degraded latency condition parameter")
	flag.Float64Var(&cfg.DegradedPacketLoss, "packet-loss-percent", 15, "simulated packet-loss scorer input")
	flag.Int64Var(&cfg.DegradedBandwidth, "bandwidth-bytes-per-second", 2*1024*1024, "degraded peer server rate limit")
	flag.Float64Var(&cfg.DegradedCPUPercent, "degraded-cpu-percent", 90, "degraded peer CPU input")
	flag.Float64Var(&cfg.DegradedMemoryPercent, "degraded-memory-percent", 85, "degraded peer memory input")
	flag.IntVar(&cfg.CPULoadWorkers, "cpu-load-workers", 2, "local CPU burner goroutines during the CPU scenario")
	flag.Parse()

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	report, err := transfer.RunDynamicExperiment(ctx, cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "dynamic experiment failed: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("Dynamic experiment complete. experiment_id=%s image_bytes=%d sha256=%s\n", report.ExperimentID, report.ImageSizeBytes, report.ImageSHA256)
	fmt.Printf("Scenarios: %d decisions=%d transfer_attempts=%d failures=%d fallbacks=%d registry_fallbacks=%d\n",
		report.Summary.ScenarioCount, report.Summary.Decisions, report.Summary.TransferAttempts,
		report.Summary.TransferFailures, report.Summary.FallbackCount, report.Summary.RegistryFallbackCount)
	for _, scenario := range report.Scenarios {
		fmt.Printf("  %-26s condition=%-42s selected=%s\n", scenario.Name, scenario.ConditionType, formatCounts(scenario.SelectedPeers))
	}
	if cfg.OutputJSON != "" {
		fmt.Printf("JSON report: %s\n", cfg.OutputJSON)
	}
	if cfg.OutputCSV != "" {
		fmt.Printf("CSV report: %s\n", cfg.OutputCSV)
	}
	encoded, _ := json.MarshalIndent(report.Summary, "", "  ")
	fmt.Printf("Summary:\n%s\n", encoded)
}

func formatCounts(counts map[string]int) string {
	if len(counts) == 0 {
		return "none"
	}
	keys := make([]string, 0, len(counts))
	for key := range counts {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := ""
	for index, key := range keys {
		if index > 0 {
			out += ", "
		}
		out += fmt.Sprintf("%s=%d", key, counts[key])
	}
	return out
}
