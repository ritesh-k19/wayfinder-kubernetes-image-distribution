package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"wayfinder/internal/bench"
	"wayfinder/internal/transfer"
)

// stringList collects a repeatable comma-separated flag.
type stringList []string

func (s *stringList) String() string { return strings.Join(*s, ",") }

func (s *stringList) Set(value string) error {
	for _, part := range strings.Split(value, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			*s = append(*s, part)
		}
	}
	return nil
}

func main() {
	cfg := bench.DefaultConfig()
	var strategies stringList
	var scenarios stringList

	flag.StringVar(&cfg.ExperimentID, "experiment-id", "benchmark-local", "experiment identifier recorded in every result row")
	flag.StringVar(&cfg.ImageFile, "image", "test-image.bin", "test image file served by every peer")
	flag.StringVar(&cfg.ConfigPath, "config", "config.example.json", "scoring configuration file")
	flag.StringVar(&cfg.OutputJSON, "json", "results/benchmark.json", "JSON report path; empty disables")
	flag.StringVar(&cfg.OutputCSV, "csv", "results/benchmark.csv", "CSV report path; empty disables")
	flag.Var(&strategies, "strategies", "comma-separated strategies to compare (default baseline-first,wayfinder)")
	flag.Var(&scenarios, "scenarios", "comma-separated scenarios; default is every documented scenario")
	flag.IntVar(&cfg.PeerCount, "peers", 3, "number of in-process HTTP peers")
	flag.IntVar(&cfg.Requests, "requests", 10, "measured requests per strategy per scenario")
	flag.IntVar(&cfg.Concurrency, "concurrency", 2, "concurrent workers per strategy")
	flag.Int64Var(&cfg.Seed, "seed", 1, "random seed used by baseline-random")
	flag.DurationVar(&cfg.RequestTimeout, "timeout", 60*time.Second, "per-transfer timeout")
	flag.DurationVar(&cfg.SettleDelay, "settle-delay", 150*time.Millisecond, "pause after establishing or restoring a condition")
	flag.DurationVar(&cfg.BaselineLatency, "baseline-latency", 2*time.Millisecond, "peer A server response delay")
	flag.DurationVar(&cfg.LatencyStep, "latency-step", 6*time.Millisecond, "added response delay per peer index")
	flag.Float64Var(&cfg.BaselineCPU, "baseline-cpu-percent", 15, "baseline peer CPU input")
	flag.Float64Var(&cfg.BaselineMemory, "baseline-memory-percent", 20, "baseline peer memory input")
	flag.IntVar(&cfg.MaxConcurrent, "capacity", 4, "baseline simultaneous-transfer capacity per peer")
	flag.IntVar(&cfg.OverloadedPeer, "overloaded-peer", 0, "zero-based peer index overloaded in the overloaded-peer scenario")
	flag.IntVar(&cfg.OverloadedMaxConc, "overloaded-capacity", 1, "simultaneous-transfer capacity of the overloaded peer")
	flag.Float64Var(&cfg.OverloadedCPU, "overloaded-cpu-percent", 85, "overloaded peer CPU input")
	flag.Float64Var(&cfg.OverloadedMemory, "overloaded-memory-percent", 80, "overloaded peer memory input")
	flag.IntVar(&cfg.DegradedPeer, "degraded-peer", 0, "zero-based peer index degraded by latency, bandwidth, and packet loss")
	flag.DurationVar(&cfg.DegradedLatency, "degraded-latency", 80*time.Millisecond, "added response delay for the latency scenario")
	flag.Int64Var(&cfg.DegradedBandwidth, "degraded-bandwidth-bytes-per-second", 512*1024, "rate limit for the bandwidth scenario")
	flag.Float64Var(&cfg.DegradedPacketLoss, "degraded-packet-loss-percent", 10, "simulated packet-loss scorer input")
	flag.IntVar(&cfg.FailurePeer, "failure-peer", 0, "zero-based peer index made unhealthy in the peer-failure scenario")
	flag.IntVar(&cfg.CPULoadWorkers, "cpu-load-workers", 1, "local CPU burner goroutines during the overloaded scenario")
	flag.StringVar(&cfg.NetworkMode, "network-mode", "simulated", "simulated (default) or tc-netem; tc-netem never applies impairment automatically")
	flag.Parse()

	if len(strategies) > 0 {
		cfg.Strategies = nil
		for _, name := range strategies {
			cfg.Strategies = append(cfg.Strategies, transfer.Strategy(name))
		}
	}
	if len(scenarios) > 0 {
		cfg.Scenarios = scenarios
	}

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	report, err := bench.Run(ctx, cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "benchmark failed: %v\n", err)
		os.Exit(1)
	}

	fmt.Printf("Benchmark complete. experiment_id=%s image_bytes=%d sha256=%s\n", report.ExperimentID, report.ImageSizeBytes, report.ImageSHA256)
	fmt.Printf("Scenarios: %d executed=%d skipped=%d requests=%d successful=%d failed=%d fallbacks=%d registry_fallbacks=%d\n",
		report.Summary.Scenarios, report.Summary.ExecutedScenarios, report.Summary.SkippedScenarios,
		report.Summary.TotalRequests, report.Summary.TotalTransfers, report.Summary.TotalFailedTransfers,
		report.Summary.TotalFallbacks, report.Summary.TotalRegistryFallbacks)
	fmt.Println()
	fmt.Println("scenario                 condition                 strategy           avg_ms    p95_ms  fail%  fb%   selected")
	for _, scenario := range report.Scenarios {
		if !scenario.Executed {
			fmt.Printf("%-24s %-24s %-17s %s\n", scenario.Name, string(scenario.ConditionKind), "not-executed", scenario.SkipReason)
			continue
		}
		for _, strategy := range scenario.Strategies {
			fmt.Printf("%-24s %-24s %-17s %8.2f %8.2f %5.1f %5.1f  %s\n",
				scenario.Name,
				string(scenario.ConditionKind),
				strategy.Strategy,
				strategy.AverageTransferMs,
				strategy.P95TransferMs,
				strategy.FailureRate*100,
				strategy.FallbackRate*100,
				formatSelection(strategy.SelectedPeerCount),
			)
		}
	}
	if cfg.OutputJSON != "" {
		fmt.Printf("\nJSON report: %s\n", cfg.OutputJSON)
	}
	if cfg.OutputCSV != "" {
		fmt.Printf("CSV report : %s\n", cfg.OutputCSV)
	}
	encoded, _ := json.MarshalIndent(report.Summary, "", "  ")
	fmt.Printf("\nSummary:\n%s\n", encoded)
}

func formatSelection(counts map[string]int) string {
	if len(counts) == 0 {
		return "none"
	}
	keys := make([]string, 0, len(counts))
	for key := range counts {
		keys = append(keys, key)
	}
	// Stable output ordering without importing sort in the summary path.
	for i := 0; i < len(keys); i++ {
		for j := i + 1; j < len(keys); j++ {
			if keys[j] < keys[i] {
				keys[i], keys[j] = keys[j], keys[i]
			}
		}
	}
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, fmt.Sprintf("%s=%d", key, counts[key]))
	}
	return strings.Join(parts, ",")
}
