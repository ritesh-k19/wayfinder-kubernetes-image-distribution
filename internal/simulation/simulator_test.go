package simulation

import (
	"testing"

	"wayfinder/internal/config"
	"wayfinder/internal/metrics"
	"wayfinder/internal/models"
	"wayfinder/internal/scoring"
)

func TestSimulatorEndToEnd(t *testing.T) {
	cfg := config.DefaultConfig()
	scoringEngine := scoring.NewEngine(cfg.Scoring)
	cluster := NewCluster()
	collector := metrics.NewCollector()

	sim := NewSimulator(cluster, scoringEngine, cfg.Registry, collector)

	img := models.ContainerImage{
		Name:      "test-image",
		Tag:       "1.0",
		SizeBytes: 10 * 1024 * 1024, // 10 MB
	}
	sim.RegisterCatalogImage(img)

	loc := models.Locality{Region: "us-east", Zone: "zone-a", Rack: "rack-1"}
	peer := models.NewPeer("peer-1", loc, models.HealthHealthy,
		models.NewTelemetry(10.0, 1000.0, 10.0, 10.0, 0.0, 0))
	peer.AddImage(img)
	cluster.RegisterPeer(peer)

	req := models.TransferRequest{
		ID:             "req-100",
		ImageName:      img.FullName(),
		ClientLocality: loc,
	}

	decision, transfer, err := sim.SimulatePull(req)
	if err != nil {
		t.Fatalf("SimulatePull error: %v", err)
	}

	if decision.SelectedPeerID != "peer-1" {
		t.Errorf("expected peer-1, got %q", decision.SelectedPeerID)
	}
	if transfer.DurationMs <= 0 {
		t.Errorf("expected positive transfer duration, got %f", transfer.DurationMs)
	}
	if transfer.BytesTransferred != img.SizeBytes {
		t.Errorf("expected %d bytes transferred, got %d", img.SizeBytes, transfer.BytesTransferred)
	}

	summary := collector.GetSummary()
	if summary.TotalRequests != 1 || summary.PeerHits != 1 {
		t.Errorf("metrics mismatch: total=%d, hits=%d", summary.TotalRequests, summary.PeerHits)
	}
}
