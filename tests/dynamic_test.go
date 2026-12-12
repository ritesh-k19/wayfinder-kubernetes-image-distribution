package tests

import (
	"testing"

	"wayfinder/internal/config"
	"wayfinder/internal/models"
	"wayfinder/internal/scoring"
	"wayfinder/internal/simulation"
)

func TestDynamicPeerReSelection(t *testing.T) {
	cfg := config.DefaultConfig()
	cluster := simulation.NewCluster()
	scoringEng := scoring.NewEngine(cfg.Scoring)
	sim := simulation.NewSimulator(cluster, scoringEng, cfg.Registry, nil)

	img := models.ContainerImage{
		Name:      "ubuntu",
		Tag:       "24.04",
		SizeBytes: 60 * 1024 * 1024,
	}
	sim.RegisterCatalogImage(img)

	clientLoc := models.Locality{Region: "us-east", Zone: "zone-a", Rack: "rack-1"}

	// Initially Peer A has significantly better telemetry than Peer B
	peerA := models.NewPeer("Peer A", clientLoc, models.HealthHealthy,
		models.NewTelemetry(10.0, 1000.0, 15.0, 20.0, 0.0, 0))
	peerA.AddImage(img)
	cluster.RegisterPeer(peerA)

	peerB := models.NewPeer("Peer B", clientLoc, models.HealthHealthy,
		models.NewTelemetry(45.0, 800.0, 40.0, 40.0, 1.0, 1))
	peerB.AddImage(img)
	cluster.RegisterPeer(peerB)

	req := models.TransferRequest{
		ID:             "req-1",
		ImageName:      img.FullName(),
		ClientLocality: clientLoc,
	}

	// 1. Initial Selection: Peer A should be selected due to superior telemetry
	sel1, _, err := sim.SimulatePull(req)
	if err != nil {
		t.Fatalf("SimulatePull failed: %v", err)
	}
	if sel1.IsRegistryFallback {
		t.Fatalf("unexpected registry fallback on initial selection")
	}
	if sel1.SelectedPeerID != "Peer A" {
		t.Fatalf("expected Peer A to be selected initially, got %q", sel1.SelectedPeerID)
	}

	// 2. Perturbation: Peer A suffers severe CPU overload and high latency
	cluster.UpdateTelemetry("Peer A", models.NewTelemetry(120.0, 200.0, 95.0, 95.0, 5.0, 8))

	// Re-run peer selection
	sel2, _, err := sim.SimulatePull(req)
	if err != nil {
		t.Fatalf("SimulatePull failed: %v", err)
	}
	if sel2.IsRegistryFallback {
		t.Fatalf("unexpected registry fallback after Peer A perturbation")
	}

	// Peer selection should adaptively switch away from Peer A to Peer B
	if sel2.SelectedPeerID == "Peer A" {
		t.Errorf("adaptive selection failed: Peer A remained selected despite severe degradation")
	}
	if sel2.SelectedPeerID != "Peer B" {
		t.Errorf("expected Peer B to be selected after Peer A degradation, got %q", sel2.SelectedPeerID)
	}

	// 3. Second Perturbation: Peer B encounters high packet loss and concurrency, while Peer A recovers
	cluster.UpdateTelemetry("Peer B", models.NewTelemetry(150.0, 100.0, 80.0, 80.0, 20.0, 10))
	cluster.UpdateTelemetry("Peer A", models.NewTelemetry(12.0, 1000.0, 18.0, 20.0, 0.0, 0))

	sel3, _, err := sim.SimulatePull(req)
	if err != nil {
		t.Fatalf("SimulatePull failed: %v", err)
	}
	if sel3.SelectedPeerID != "Peer A" {
		t.Errorf("expected adaptive switch back to Peer A following recovery, got %q", sel3.SelectedPeerID)
	}
}
