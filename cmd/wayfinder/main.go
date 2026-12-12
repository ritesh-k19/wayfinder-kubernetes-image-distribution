package main

import (
	"flag"
	"fmt"
	"os"
	"strings"

	"wayfinder/internal/config"
	"wayfinder/internal/metrics"
	"wayfinder/internal/models"
	"wayfinder/internal/scoring"
	"wayfinder/internal/simulation"
)

func main() {
	configPath := flag.String("config", "config.example.json", "Path to JSON configuration file")
	flag.Parse()

	// 1. Load configuration (experimental baseline weights and normalization limits)
	var cfg *config.Config
	var err error
	if _, statErr := os.Stat(*configPath); statErr == nil {
		cfg, err = config.LoadConfig(*configPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Warning: failed to load %s (%v), using default config\n", *configPath, err)
			def := config.DefaultConfig()
			cfg = &def
		} else {
			fmt.Printf("[Config] Loaded experimental baseline weights from %s\n", *configPath)
		}
	} else {
		def := config.DefaultConfig()
		cfg = &def
		fmt.Println("[Config] Using built-in baseline configuration")
	}

	// 2. Initialize Core Components
	scoringEngine := scoring.NewEngine(cfg.Scoring)
	cluster := simulation.NewCluster()
	metricsCollector := metrics.NewCollector()
	sim := simulation.NewSimulator(cluster, scoringEngine, cfg.Registry, metricsCollector)

	// Register sample container image
	ubuntuImg := models.ContainerImage{
		Name:      "ubuntu",
		Tag:       "24.04",
		Digest:    "sha256:e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
		SizeBytes: 75 * 1024 * 1024, // 75 MB
	}
	sim.RegisterCatalogImage(ubuntuImg)

	// Client requesting the image is located in Zone 1, Rack 1
	clientLocality := models.Locality{Region: "us-east", Zone: "us-east-1a", Rack: "rack-1"}

	// 3. Populate Cluster with Initial Peer Nodes
	// Peer A: Local rack/zone, low latency, low load, 0 transfers
	peerA := models.NewPeer("Peer A",
		models.Locality{Region: "us-east", Zone: "us-east-1a", Rack: "rack-1"},
		models.HealthHealthy,
		models.NewTelemetry(10.0, 1000.0, 15.0, 20.0, 0.0, 0),
	)
	peerA.AddImage(ubuntuImg)
	cluster.RegisterPeer(peerA)

	// Peer B: Same zone, rack 2, slightly higher latency, moderate load
	peerB := models.NewPeer("Peer B",
		models.Locality{Region: "us-east", Zone: "us-east-1a", Rack: "rack-2"},
		models.HealthHealthy,
		models.NewTelemetry(25.0, 800.0, 25.0, 30.0, 0.0, 0),
	)
	peerB.AddImage(ubuntuImg)
	cluster.RegisterPeer(peerB)

	// Peer C: Different zone, higher latency, low load
	peerC := models.NewPeer("Peer C",
		models.Locality{Region: "us-east", Zone: "us-east-1b", Rack: "rack-1"},
		models.HealthHealthy,
		models.NewTelemetry(50.0, 600.0, 10.0, 15.0, 0.0, 0),
	)
	peerC.AddImage(ubuntuImg)
	cluster.RegisterPeer(peerC)

	printHeader("WAYFINDER: ADAPTIVE PEER SELECTION SIMULATOR")
	fmt.Printf("Baseline Scoring Weights (Experimental):\n")
	fmt.Printf("  Latency: %.2f | Load: %.2f | Active Transfers: %.2f | Packet Loss: %.2f | Locality: %.2f\n",
		cfg.Scoring.Weights.Latency, cfg.Scoring.Weights.Load, cfg.Scoring.Weights.Transfers,
		cfg.Scoring.Weights.PacketLoss, cfg.Scoring.Weights.Locality)
	fmt.Printf("Scoring model: Normalized multi-factor, lower score is better.\n")
	fmt.Printf("[NOTICE] Phase 1 Prototype: All transfer durations are purely SYNTHETIC / SIMULATED models.\n")
	fmt.Printf("         Do NOT use simulated transfer durations as evidence of real Wayfinder performance.\n\n")

	// =========================================================================
	// SCENARIO 1: Initial Baseline State
	// =========================================================================
	printSection("SCENARIO 1: Initial Baseline State")
	req1 := models.TransferRequest{
		ID:             "req-001",
		ImageName:      "ubuntu:24.04",
		ClientNodeID:   "client-node-01",
		ClientLocality: clientLocality,
	}
	runAndPrintStep(sim, req1)

	// =========================================================================
	// SCENARIO 2: Dynamic Telemetry Update - Peer A Becomes Heavily Loaded
	// =========================================================================
	printSection("SCENARIO 2: Dynamic Telemetry Perturbation - Peer A Overloaded")
	fmt.Println(">> [Telemetry Event] Peer A CPU spikes to 95%, Memory to 90%, active transfers jump to 8, latency rises to 65ms.")
	cluster.UpdateTelemetry("Peer A", models.NewTelemetry(65.0, 400.0, 95.0, 90.0, 1.0, 8))

	req2 := models.TransferRequest{
		ID:             "req-002",
		ImageName:      "ubuntu:24.04",
		ClientNodeID:   "client-node-01",
		ClientLocality: clientLocality,
	}
	runAndPrintStep(sim, req2)

	// =========================================================================
	// SCENARIO 3: Dynamic Telemetry Update - Peer B Suffers Network Congestion
	// =========================================================================
	printSection("SCENARIO 3: Dynamic Telemetry Perturbation - Peer B Network Congestion")
	fmt.Println(">> [Telemetry Event] Peer B encounters 15% packet loss, 6 concurrent transfers, and latency jumps to 85ms.")
	cluster.UpdateTelemetry("Peer B", models.NewTelemetry(85.0, 300.0, 60.0, 65.0, 15.0, 6))

	req3 := models.TransferRequest{
		ID:             "req-003",
		ImageName:      "ubuntu:24.04",
		ClientNodeID:   "client-node-01",
		ClientLocality: clientLocality,
	}
	runAndPrintStep(sim, req3)

	// =========================================================================
	// SCENARIO 4: Peer Failure & Health Eligibility Gate
	// =========================================================================
	printSection("SCENARIO 4: Peer Failure & Health Eligibility Gate")
	fmt.Println(">> [Health Event] Peer C crashes and becomes UNHEALTHY.")
	cluster.UpdateHealth("Peer C", models.HealthUnhealthy)

	req4 := models.TransferRequest{
		ID:             "req-004",
		ImageName:      "ubuntu:24.04",
		ClientNodeID:   "client-node-01",
		ClientLocality: clientLocality,
	}
	runAndPrintStep(sim, req4)

	// =========================================================================
	// SCENARIO 5: Image Missing / Fallback to Central Registry
	// =========================================================================
	printSection("SCENARIO 5: Uncached Image Request & Central Registry Fallback")
	fmt.Println(">> [Image Request] Client requests 'alpine:3.20' which is not cached on any cluster peer.")
	req5 := models.TransferRequest{
		ID:             "req-005",
		ImageName:      "alpine:3.20",
		ClientNodeID:   "client-node-01",
		ClientLocality: clientLocality,
	}
	runAndPrintStep(sim, req5)

	// =========================================================================
	// FINAL METRICS REPORT
	// =========================================================================
	printSection("SIMULATION METRICS SUMMARY")
	metricsSummary := metricsCollector.GetSummary()
	fmt.Println(metricsSummary.Format())
}

func runAndPrintStep(sim *simulation.Simulator, req models.TransferRequest) {
	fmt.Printf("Image: %s\n", req.ImageName)

	decision, transfer, err := sim.SimulatePull(req)
	if err != nil {
		fmt.Printf("Error running transfer simulation: %v\n\n", err)
		return
	}

	for _, cs := range decision.CandidateScores {
		if !cs.Eligible {
			fmt.Printf("%s: INELIGIBLE (%s)\n", cs.PeerID, cs.IneligibilityReason)
		} else {
			fmt.Printf("%s score: %.3f (lat: %.2f, load: %.2f, trans: %.2f, loss: %.2f, loc: %.2f, health_pen: %.1f)\n",
				cs.PeerID, cs.TotalScore, cs.WeightedLatency, cs.WeightedLoad,
				cs.WeightedTransfers, cs.WeightedPacketLoss, cs.WeightedLocality, cs.HealthPenalty)
		}
	}

	if decision.IsRegistryFallback {
		fmt.Printf("Selected peer: [REGISTRY FALLBACK -> %s]\n", transfer.Source.SourceID)
		fmt.Printf("Reason: %s\n", decision.Reason)
	} else {
		fmt.Printf("Selected peer: %s\n", decision.SelectedPeerID)
		fmt.Printf("Reason: %s\n", decision.Reason)
	}
	fmt.Printf("Transfer (SIMULATED): source=%s, simulated_duration=%.1f ms, size=%.1f MB\n\n",
		transfer.Source.SourceID, transfer.DurationMs, float64(transfer.BytesTransferred)/(1024*1024))
}

func printHeader(title string) {
	fmt.Println(strings.Repeat("=", 75))
	fmt.Printf("  %s\n", title)
	fmt.Println(strings.Repeat("=", 75))
}

func printSection(title string) {
	fmt.Println(strings.Repeat("-", 75))
	fmt.Println(title)
	fmt.Println(strings.Repeat("-", 75))
}
