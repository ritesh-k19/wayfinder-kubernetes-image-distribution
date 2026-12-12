package simulation

import (
	"fmt"
	"math"
	"time"

	"wayfinder/internal/config"
	"wayfinder/internal/metrics"
	"wayfinder/internal/models"
	"wayfinder/internal/scoring"
)

// Simulator orchestrates cluster state, the scoring engine, and transfer executions.
type Simulator struct {
	Cluster      *Cluster
	Engine       *scoring.Engine
	Registry     config.RegistryConfig
	Metrics      *metrics.Collector
	ImageCatalog map[string]models.ContainerImage
}

// NewSimulator builds a new simulator instance.
func NewSimulator(cluster *Cluster, engine *scoring.Engine, registry config.RegistryConfig, collector *metrics.Collector) *Simulator {
	if collector == nil {
		collector = metrics.NewCollector()
	}
	return &Simulator{
		Cluster:      cluster,
		Engine:       engine,
		Registry:     registry,
		Metrics:      collector,
		ImageCatalog: make(map[string]models.ContainerImage),
	}
}

// RegisterCatalogImage adds an image definition to the simulator catalog.
func (s *Simulator) RegisterCatalogImage(img models.ContainerImage) {
	s.ImageCatalog[img.FullName()] = img
	s.ImageCatalog[img.Name] = img
}

// SimulatePull handles an image pull request from a client node through adaptive peer selection.
func (s *Simulator) SimulatePull(req models.TransferRequest) (models.SelectionResult, models.TransferResult, error) {
	if req.Timestamp.IsZero() {
		req.Timestamp = time.Now()
	}

	// Resolve image metadata
	img, exists := s.ImageCatalog[req.ImageName]
	var sizeBytes int64 = 50 * 1024 * 1024 // Default 50MB if not in catalog
	if exists && img.SizeBytes > 0 {
		sizeBytes = img.SizeBytes
	}
	sizeMB := float64(sizeBytes) / (1024 * 1024)

	// Step 1: Gather cluster peer snapshots
	snapshots := s.Cluster.GetAllSnapshots()

	// Step 2: Run adaptive scoring engine
	decision := s.Engine.SelectBestPeer(snapshots, req.ImageName, req.ClientLocality)
	s.Metrics.RecordDecision(decision)

	var transferRes models.TransferResult

	// Step 3: Handle Fallback vs Peer Transfer
	if decision.IsRegistryFallback {
		// Transfer from upstream central registry
		durationMs := s.calculateTransferDuration(sizeMB, s.Registry.BandwidthMbps, s.Registry.LatencyMs, 0.0, 1)
		transferRes = models.TransferResult{
			Request: req,
			Source: models.TransferSource{
				Type:          models.SourceRegistry,
				SourceID:      s.Registry.Name,
				BandwidthMbps: s.Registry.BandwidthMbps,
				LatencyMs:     s.Registry.LatencyMs,
			},
			EstimatedScore:   0,
			DurationMs:       durationMs,
			BytesTransferred: sizeBytes,
			Success:          true,
			CompletedAt:      time.Now(),
		}
	} else {
		// Transfer from selected peer
		peer, err := s.Cluster.GetPeer(decision.SelectedPeerID)
		if err != nil {
			return decision, transferRes, fmt.Errorf("selected peer %q not found: %w", decision.SelectedPeerID, err)
		}

		// Account for active transfer load
		peer.IncrementActiveTransfers()
		telem := peer.GetTelemetry()

		durationMs := s.calculateTransferDuration(
			sizeMB,
			telem.BandwidthMbps,
			telem.LatencyMs,
			telem.PacketLossPercent,
			telem.ActiveTransfers,
		)

		peer.DecrementActiveTransfers()

		transferRes = models.TransferResult{
			Request: req,
			Source: models.TransferSource{
				Type:          models.SourcePeer,
				SourceID:      peer.ID,
				BandwidthMbps: telem.BandwidthMbps,
				LatencyMs:     telem.LatencyMs,
			},
			EstimatedScore:   decision.SelectedScore,
			DurationMs:       durationMs,
			BytesTransferred: sizeBytes,
			Success:          true,
			CompletedAt:      time.Now(),
		}
	}

	s.Metrics.RecordTransfer(transferRes)
	return decision, transferRes, nil
}

// calculateTransferDuration computes a SYNTHETIC / SIMULATED network transfer duration
// for prototype exploration only.
// WARNING: This is a synthetic analytical heuristic and must NOT be used as evidence
// of real-world Wayfinder performance. Real measured transfer duration will be benchmarked
// in Phase 3 under actual Kubernetes cluster networking.
func (s *Simulator) calculateTransferDuration(sizeMB, bandwidthMbps, latencyMs, packetLossPct float64, activeTransfers int) float64 {
	if bandwidthMbps <= 0 {
		bandwidthMbps = 1.0
	}
	if activeTransfers <= 0 {
		activeTransfers = 1
	}

	// Loss penalty factor on TCP throughput
	lossPenalty := math.Max(0.1, 1.0-(0.7*(packetLossPct/100.0)))

	// Shared bandwidth across active transfers
	effectiveBandwidth := math.Max(0.5, (bandwidthMbps*lossPenalty)/float64(activeTransfers))

	// Data serialization time: (Megabits / Mbps) * 1000 = ms
	serializationMs := (sizeMB * 8.0 / effectiveBandwidth) * 1000.0

	// Total duration = serialization delay + RTT setup latency
	return serializationMs + latencyMs
}
