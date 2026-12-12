package tests

import (
	"strings"
	"testing"

	"wayfinder/internal/config"
	"wayfinder/internal/models"
	"wayfinder/internal/scoring"
)

func TestScoringLowerIsBetter(t *testing.T) {
	cfg := config.DefaultConfig().Scoring
	engine := scoring.NewEngine(cfg)

	locality := models.Locality{Region: "us-east", Zone: "zone-a", Rack: "rack-1"}
	image := models.ContainerImage{Name: "ubuntu", Tag: "24.04"}

	// Peer Fast has low latency and low load
	peerFast := models.NewPeer("peer-fast", locality, models.HealthHealthy,
		models.NewTelemetry(10.0, 1000.0, 10.0, 10.0, 0.0, 0))
	peerFast.AddImage(image)

	// Peer Slow has higher latency and higher load
	peerSlow := models.NewPeer("peer-slow", locality, models.HealthHealthy,
		models.NewTelemetry(80.0, 1000.0, 80.0, 80.0, 0.0, 0))
	peerSlow.AddImage(image)

	scoreFast := engine.EvaluatePeer(peerFast.CloneSnapshot(), image.FullName(), locality)
	scoreSlow := engine.EvaluatePeer(peerSlow.CloneSnapshot(), image.FullName(), locality)

	if !scoreFast.Eligible || !scoreSlow.Eligible {
		t.Fatalf("both peers should be eligible")
	}

	// Lower score is better
	if scoreFast.TotalScore >= scoreSlow.TotalScore {
		t.Errorf("expected peerFast total score (%.3f) to be strictly lower than peerSlow (%.3f)",
			scoreFast.TotalScore, scoreSlow.TotalScore)
	}
}

func TestNormalizationClamping(t *testing.T) {
	cfg := config.DefaultConfig().Scoring
	cfg.Normalization.MaxReferenceLatencyMs = 200.0
	cfg.Normalization.MaxReferenceTransfers = 10
	cfg.Normalization.MaxReferencePacketLossPct = 20.0

	engine := scoring.NewEngine(cfg)
	locality := models.Locality{Region: "us-east", Zone: "zone-a", Rack: "rack-1"}
	image := models.ContainerImage{Name: "ubuntu", Tag: "24.04"}

	// Provide extreme values far exceeding reference maximums
	extremePeer := models.NewPeer("peer-extreme", locality, models.HealthHealthy,
		models.NewTelemetry(9999.0, 100.0, 100.0, 100.0, 100.0, 50))
	extremePeer.AddImage(image)

	breakdown := engine.EvaluatePeer(extremePeer.CloneSnapshot(), image.FullName(), locality)

	// Normalized factors must be clamped at 1.0
	if breakdown.NormalizedLatency > 1.0 {
		t.Errorf("NormalizedLatency should be clamped to <= 1.0, got %.3f", breakdown.NormalizedLatency)
	}
	if breakdown.NormalizedLoad > 1.0 {
		t.Errorf("NormalizedLoad should be clamped to <= 1.0, got %.3f", breakdown.NormalizedLoad)
	}
	if breakdown.NormalizedTransfers > 1.0 {
		t.Errorf("NormalizedTransfers should be clamped to <= 1.0, got %.3f", breakdown.NormalizedTransfers)
	}
	if breakdown.NormalizedPacketLoss > 1.0 {
		t.Errorf("NormalizedPacketLoss should be clamped to <= 1.0, got %.3f", breakdown.NormalizedPacketLoss)
	}
}

func TestExplainableReasonGeneration(t *testing.T) {
	cfg := config.DefaultConfig().Scoring
	engine := scoring.NewEngine(cfg)

	clientLoc := models.Locality{Region: "us-east", Zone: "zone-a", Rack: "rack-1"}
	image := models.ContainerImage{Name: "ubuntu", Tag: "24.04"}

	p1 := models.NewPeer("p1", clientLoc, models.HealthHealthy,
		models.NewTelemetry(15.0, 1000.0, 10.0, 10.0, 0.0, 0))
	p1.AddImage(image)

	p2 := models.NewPeer("p2", clientLoc, models.HealthHealthy,
		models.NewTelemetry(60.0, 1000.0, 50.0, 50.0, 0.0, 3))
	p2.AddImage(image)

	snapshots := []models.PeerSnapshot{p1.CloneSnapshot(), p2.CloneSnapshot()}
	result := engine.SelectBestPeer(snapshots, image.FullName(), clientLoc)

	if result.SelectedPeerID != "p1" {
		t.Fatalf("expected p1 to be selected, got %s", result.SelectedPeerID)
	}

	if result.Reason == "" {
		t.Errorf("expected explainable reason string to not be empty")
	}

	// Verify reason does NOT contain old forbidden terminology
	for _, forbidden := range []string{"predicted transfer time", "predicted transfer cost"} {
		if containsIgnoreCase(result.Reason, forbidden) {
			t.Errorf("reason should not contain %q, got %q", forbidden, result.Reason)
		}
	}
}

func containsIgnoreCase(s, substr string) bool {
	return strings.Contains(strings.ToLower(s), strings.ToLower(substr))
}
