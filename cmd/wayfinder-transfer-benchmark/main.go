package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	"time"

	"wayfinder/internal/transfer"
)

func main() {
	cfg := transfer.BenchmarkConfig{}
	flag.StringVar(&cfg.ImageFile, "image", "test-image.bin", "test image file to serve")
	flag.StringVar(&cfg.ConfigPath, "config", "config.example.json", "scoring configuration file")
	flag.IntVar(&cfg.PeerCount, "peers", 3, "number of in-process HTTP peers")
	flag.IntVar(&cfg.RequestsPerStrategy, "requests", 20, "requests per strategy")
	flag.IntVar(&cfg.Workers, "workers", 4, "concurrent workers per strategy")
	flag.DurationVar(&cfg.RequestTimeout, "timeout", 30*time.Second, "per-transfer timeout")
	flag.Int64Var(&cfg.Seed, "seed", 1, "random seed for baseline selection")
	flag.StringVar(&cfg.OutputJSON, "json", "results/transfer-benchmark.json", "JSON report path; empty disables")
	flag.StringVar(&cfg.OutputCSV, "csv", "results/transfer-benchmark.csv", "CSV report path; empty disables")
	flag.IntVar(&cfg.MaxConcurrentTransfers, "capacity", 4, "normal peer simultaneous transfer capacity")
	flag.Int64Var(&cfg.BandwidthBytesPerSecond, "bandwidth-bytes-per-second", 0, "normal peer limit; 0 is unlimited")
	flag.IntVar(&cfg.OverloadedPeer, "overloaded-peer", 0, "zero-based overloaded peer index; -1 disables")
	flag.IntVar(&cfg.OverloadedMaxConcurrent, "overloaded-capacity", 1, "overloaded peer simultaneous capacity")
	flag.Int64Var(&cfg.OverloadedBandwidthBytes, "overloaded-bandwidth-bytes-per-second", 0, "overloaded peer limit; 0 is unlimited")
	flag.IntVar(&cfg.UnavailablePeer, "unavailable-peer", -1, "zero-based peer to mark unavailable; -1 disables")
	selectedFailurePeer := -1
	flag.IntVar(&selectedFailurePeer, "selected-failure-peer", -1, "zero-based healthy-looking peer whose image requests fail; -1 disables")
	flag.Float64Var(&cfg.BaseRTTMs, "base-rtt-ms", 5, "baseline peer RTT input")
	flag.Float64Var(&cfg.RTTStepMs, "rtt-step-ms", 2, "per-peer RTT input increment")
	flag.Float64Var(&cfg.CPUPercent, "cpu-percent", 20, "normal peer CPU input")
	flag.Float64Var(&cfg.MemoryPercent, "memory-percent", 30, "normal peer memory input")
	flag.Float64Var(&cfg.OverloadedCPUPercent, "overloaded-cpu-percent", 85, "overloaded peer CPU input")
	flag.Float64Var(&cfg.OverloadedMemoryPercent, "overloaded-memory-percent", 80, "overloaded peer memory input")
	flag.Parse()
	cfg.SelectedFailurePeer = selectedFailurePeer
	cfg.SelectedFailureEnabled = selectedFailurePeer >= 0

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	report, err := transfer.RunBenchmark(ctx, cfg)
	if err != nil {
		fmt.Fprintf(os.Stderr, "benchmark failed: %v\n", err)
		os.Exit(1)
	}
	encoded, _ := json.MarshalIndent(report.Summaries, "", "  ")
	fmt.Printf("Transfer benchmark complete. Image bytes=%d sha256=%s\n", report.ImageSizeBytes, report.ImageSHA256)
	fmt.Printf("Summaries:\n%s\n", encoded)
	if cfg.OutputJSON != "" {
		fmt.Printf("JSON report: %s\n", cfg.OutputJSON)
	}
	if cfg.OutputCSV != "" {
		fmt.Printf("CSV report: %s\n", cfg.OutputCSV)
	}
}
