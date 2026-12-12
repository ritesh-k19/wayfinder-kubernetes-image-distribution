package scoring

import (
	"testing"

	"wayfinder/internal/config"
	"wayfinder/internal/models"
)

func TestEngineNormalization(t *testing.T) {
	cfg := config.DefaultConfig().Scoring
	cfg.Normalization.MaxReferenceLatencyMs = 100.0
	cfg.Normalization.MaxReferenceTransfers = 5
	cfg.Normalization.MaxReferencePacketLossPct = 10.0

	engine := NewEngine(cfg)

	// Halfway values
	if normLat := engine.normalizeLatency(50.0); normLat != 0.5 {
		t.Errorf("expected 0.5 for 50ms/100ms, got %f", normLat)
	}
	if normTrans := engine.normalizeTransfers(2); normTrans != 0.4 {
		t.Errorf("expected 0.4 for 2/5 transfers, got %f", normTrans)
	}
	if normLoss := engine.normalizePacketLoss(5.0); normLoss != 0.5 {
		t.Errorf("expected 0.5 for 5%%/10%% loss, got %f", normLoss)
	}
	if normLoad := engine.normalizeLoad(40.0, 60.0); normLoad != 0.5 {
		t.Errorf("expected 0.5 for 40%% cpu, 60%% mem composite, got %f", normLoad)
	}
}

func TestEngineRejectsUnknownHealth(t *testing.T) {
	cfg := config.DefaultConfig().Scoring
	engine := NewEngine(cfg)
	locality := models.Locality{Region: "us-east", Zone: "zone-a", Rack: "rack-1"}
	image := models.ContainerImage{Name: "app", Tag: "v1"}
	peer := models.NewPeer("unknown-health", locality, models.HealthStatus("UNKNOWN"),
		models.NewTelemetry(10, 100, 10, 10, 0, 0))
	peer.AddImage(image)

	result := engine.SelectBestPeer([]models.PeerSnapshot{peer.CloneSnapshot()}, image.FullName(), locality)
	if !result.IsRegistryFallback {
		t.Fatal("expected unknown health state to be ineligible")
	}
}

func TestEngineFallbackThreshold(t *testing.T) {
	cfg := config.DefaultConfig().Scoring
	cfg.FallbackThresholdScore = 1.0 // Very low threshold to trigger fallback
	engine := NewEngine(cfg)

	clientLoc := models.Locality{Region: "us-east", Zone: "zone-a", Rack: "rack-1"}
	img := models.ContainerImage{Name: "app", Tag: "v1"}

	// High-cost peer that will exceed the 1.0 threshold
	peer := models.NewPeer("peer-expensive", clientLoc, models.HealthHealthy,
		models.NewTelemetry(180.0, 100.0, 90.0, 90.0, 15.0, 8))
	peer.AddImage(img)

	result := engine.SelectBestPeer([]models.PeerSnapshot{peer.CloneSnapshot()}, img.FullName(), clientLoc)
	if !result.IsRegistryFallback {
		t.Errorf("expected fallback when best score exceeds threshold, got peer %q with score %f",
			result.SelectedPeerID, result.SelectedScore)
	}
}
