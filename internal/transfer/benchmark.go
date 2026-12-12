package transfer

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"wayfinder/internal/config"
	"wayfinder/internal/models"
	"wayfinder/internal/scoring"
)

// BenchmarkConfig controls an in-process, real-HTTP transfer experiment.
type BenchmarkConfig struct {
	ImageFile                string
	ConfigPath               string
	PeerCount                int
	RequestsPerStrategy      int
	Workers                  int
	RequestTimeout           time.Duration
	Seed                     int64
	OutputJSON               string
	OutputCSV                string
	MaxConcurrentTransfers   int
	BandwidthBytesPerSecond  int64
	OverloadedPeer           int
	OverloadedMaxConcurrent  int
	OverloadedBandwidthBytes int64
	UnavailablePeer          int
	SelectedFailurePeer      int
	SelectedFailureEnabled   bool
	BaseRTTMs                float64
	RTTStepMs                float64
	CPUPercent               float64
	MemoryPercent            float64
	OverloadedCPUPercent     float64
	OverloadedMemoryPercent  float64
}

// RunBenchmark starts one HTTP server per peer, runs baseline-first,
// baseline-random, and adaptive Wayfinder strategies, and writes durable
// JSON/CSV results when output paths are supplied.
func RunBenchmark(ctx context.Context, cfg BenchmarkConfig) (BenchmarkReport, error) {
	if err := validateBenchmarkConfig(cfg); err != nil {
		return BenchmarkReport{}, err
	}
	if ctx == nil {
		ctx = context.Background()
	}

	scoringConfig := config.DefaultConfig()
	if cfg.ConfigPath != "" {
		loaded, err := config.LoadConfig(cfg.ConfigPath)
		if err != nil {
			return BenchmarkReport{}, err
		}
		scoringConfig = *loaded
	}
	engineConfig := scoringConfig.Scoring

	imageName := filepath.Base(cfg.ImageFile)
	servers := make([]*Server, 0, cfg.PeerCount)
	closeServers := func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		for _, server := range servers {
			_ = server.Close(closeCtx)
		}
	}
	defer closeServers()

	peers := make([]*Peer, 0, cfg.PeerCount)
	for index := 0; index < cfg.PeerCount; index++ {
		capacity := cfg.MaxConcurrentTransfers
		bandwidth := cfg.BandwidthBytesPerSecond
		cpu := cfg.CPUPercent
		memory := cfg.MemoryPercent
		if index == cfg.OverloadedPeer {
			capacity = cfg.OverloadedMaxConcurrent
			bandwidth = cfg.OverloadedBandwidthBytes
			cpu = cfg.OverloadedCPUPercent
			memory = cfg.OverloadedMemoryPercent
		}
		server, err := NewServer(ServerConfig{
			Name:                    fmt.Sprintf("peer-%d", index),
			ImagePath:               cfg.ImageFile,
			ListenAddr:              "127.0.0.1:0",
			MaxConcurrentTransfers:  capacity,
			BandwidthBytesPerSecond: bandwidth,
		})
		if err != nil {
			return BenchmarkReport{}, err
		}
		if err := server.Start(); err != nil {
			return BenchmarkReport{}, err
		}
		servers = append(servers, server)
		if index == cfg.UnavailablePeer {
			server.SetHealthy(false)
		}
		if cfg.SelectedFailureEnabled && index == cfg.SelectedFailurePeer {
			server.SetRejectImageRequests(true)
		}
		peers = append(peers, NewPeer(
			server.Name(),
			server.URL(),
			models.Locality{Region: "local", Zone: "local-zone", Rack: server.Name()},
			models.HealthHealthy,
			cpu,
			memory,
			cfg.BaseRTTMs+float64(index)*cfg.RTTStepMs,
			0,
			imageName,
		))
		peers[len(peers)-1].Server = server
	}

	for _, peer := range peers {
		if peer.Server == nil {
			continue
		}
		if rtt, probeErr := ProbeRTT(ctx, peer.Endpoint); probeErr == nil {
			peer.RTTMs = float64(rtt.Microseconds()) / 1000.0
		}
	}

	report := BenchmarkReport{
		GeneratedAt:         time.Now().UTC(),
		ImageFile:           cfg.ImageFile,
		ImageSizeBytes:      servers[0].ImageSize(),
		ImageSHA256:         servers[0].ImageSHA256(),
		RequestsPerStrategy: cfg.RequestsPerStrategy,
		Workers:             cfg.Workers,
		Strategies:          []string{string(BaselineFirst), string(BaselineRandom), string(Wayfinder)},
		Summaries:           make(map[string]TransferSummary),
	}
	clientLocality := models.Locality{Region: "local", Zone: "local-zone", Rack: "client"}
	for strategyIndex, strategy := range []Strategy{BaselineFirst, BaselineRandom, Wayfinder} {
		metrics := NewTransferMetrics()
		executor := NewExecutor(
			peers,
			scoring.NewEngine(engineConfig),
			NewDownloader(cfg.RequestTimeout),
			metrics,
			cfg.Seed+int64(strategyIndex+1)*1000,
		)
		records, err := runStrategy(ctx, executor, strategy, imageName, clientLocality, cfg.RequestsPerStrategy, cfg.Workers, cfg.RequestTimeout)
		if err != nil {
			return BenchmarkReport{}, err
		}
		report.Records = append(report.Records, records...)
		report.Summaries[string(strategy)] = metrics.Summary()
	}

	if err := WriteJSONReport(cfg.OutputJSON, report); err != nil {
		return BenchmarkReport{}, err
	}
	if err := WriteCSVReport(cfg.OutputCSV, report.Records); err != nil {
		return BenchmarkReport{}, err
	}
	return report, nil
}

func validateBenchmarkConfig(cfg BenchmarkConfig) error {
	if cfg.ImageFile == "" {
		return fmt.Errorf("image file is required")
	}
	if cfg.PeerCount <= 0 {
		return fmt.Errorf("peer count must be positive")
	}
	if cfg.RequestsPerStrategy <= 0 {
		return fmt.Errorf("requests per strategy must be positive")
	}
	if cfg.Workers <= 0 {
		return fmt.Errorf("workers must be positive")
	}
	if cfg.RequestTimeout <= 0 {
		return fmt.Errorf("request timeout must be positive")
	}
	if cfg.MaxConcurrentTransfers <= 0 || cfg.OverloadedMaxConcurrent <= 0 {
		return fmt.Errorf("transfer capacities must be positive")
	}
	if cfg.BandwidthBytesPerSecond < 0 || cfg.OverloadedBandwidthBytes < 0 {
		return fmt.Errorf("bandwidth values must be non-negative")
	}
	if cfg.OverloadedPeer < -1 || cfg.OverloadedPeer >= cfg.PeerCount {
		return fmt.Errorf("overloaded peer must be -1 or within peer count")
	}
	if cfg.UnavailablePeer < -1 || cfg.UnavailablePeer >= cfg.PeerCount {
		return fmt.Errorf("unavailable peer must be -1 or within peer count")
	}
	if cfg.SelectedFailureEnabled && (cfg.SelectedFailurePeer < 0 || cfg.SelectedFailurePeer >= cfg.PeerCount) {
		return fmt.Errorf("selected failure peer must be within peer count when enabled")
	}
	return nil
}

func runStrategy(ctx context.Context, executor *Executor, strategy Strategy, image string, locality models.Locality, requests, workers int, timeout time.Duration) ([]ExecutionRecord, error) {
	jobs := make(chan int)
	records := make([]ExecutionRecord, requests)
	var wg sync.WaitGroup
	wg.Add(workers)
	for worker := 0; worker < workers; worker++ {
		go func() {
			defer wg.Done()
			for index := range jobs {
				requestCtx, cancel := context.WithTimeout(ctx, timeout)
				records[index] = executor.Execute(requestCtx, ExecutionRequest{
					RequestID:      fmt.Sprintf("%s-%04d", strategy, index),
					Strategy:       strategy,
					Image:          image,
					ClientLocality: locality,
				})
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
