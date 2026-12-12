package tests

import (
	"testing"

	"wayfinder/internal/config"
	"wayfinder/internal/models"
	"wayfinder/internal/scoring"
	"wayfinder/internal/simulation"
)

func TestImageAvailabilityGate(t *testing.T) {
	cfg := config.DefaultConfig()
	engine := scoring.NewEngine(cfg.Scoring)
	cluster := simulation.NewCluster()
	sim := simulation.NewSimulator(cluster, engine, cfg.Registry, nil)

	loc := models.Locality{Region: "us-east", Zone: "zone-a", Rack: "rack-1"}
	cachedImg := models.ContainerImage{Name: "redis", Tag: "7.0", SizeBytes: 30 * 1024 * 1024}
	uncachedImg := models.ContainerImage{Name: "postgres", Tag: "16", SizeBytes: 80 * 1024 * 1024}

	sim.RegisterCatalogImage(cachedImg)
	sim.RegisterCatalogImage(uncachedImg)

	peer := models.NewPeer("peer-1", loc, models.HealthHealthy,
		models.NewTelemetry(10.0, 1000.0, 10.0, 10.0, 0.0, 0))
	peer.AddImage(cachedImg)
	cluster.RegisterPeer(peer)

	// Request cached image -> Peer should be selected
	reqCached := models.TransferRequest{
		ID:             "req-cached",
		ImageName:      cachedImg.FullName(),
		ClientLocality: loc,
	}
	selCached, _, err := sim.SimulatePull(reqCached)
	if err != nil {
		t.Fatalf("SimulatePull failed: %v", err)
	}
	if selCached.IsRegistryFallback {
		t.Errorf("expected peer selection for cached image, got registry fallback")
	}
	if selCached.SelectedPeerID != "peer-1" {
		t.Errorf("expected peer-1 to be selected, got %q", selCached.SelectedPeerID)
	}

	// Request uncached image -> Must fall back to registry via Image Availability Gate
	reqUncached := models.TransferRequest{
		ID:             "req-uncached",
		ImageName:      uncachedImg.FullName(),
		ClientLocality: loc,
	}
	selUncached, transferUncached, err := sim.SimulatePull(reqUncached)
	if err != nil {
		t.Fatalf("SimulatePull failed: %v", err)
	}
	if !selUncached.IsRegistryFallback {
		t.Errorf("expected registry fallback for uncached image, got peer %q", selUncached.SelectedPeerID)
	}
	if transferUncached.Source.Type != models.SourceRegistry {
		t.Errorf("expected transfer source REGISTRY, got %v", transferUncached.Source.Type)
	}
}

func TestHealthStatusEligibilityGate(t *testing.T) {
	cfg := config.DefaultConfig()
	engine := scoring.NewEngine(cfg.Scoring)
	cluster := simulation.NewCluster()
	sim := simulation.NewSimulator(cluster, engine, cfg.Registry, nil)

	loc := models.Locality{Region: "us-east", Zone: "zone-a", Rack: "rack-1"}
	img := models.ContainerImage{Name: "nginx", Tag: "1.25", SizeBytes: 20 * 1024 * 1024}
	sim.RegisterCatalogImage(img)

	// Peer A has superior latency but is UNHEALTHY
	peerA := models.NewPeer("peer-a", loc, models.HealthUnhealthy,
		models.NewTelemetry(5.0, 1000.0, 5.0, 5.0, 0.0, 0))
	peerA.AddImage(img)
	cluster.RegisterPeer(peerA)

	// Peer B has modest latency and is HEALTHY
	peerB := models.NewPeer("peer-b", loc, models.HealthHealthy,
		models.NewTelemetry(40.0, 800.0, 30.0, 30.0, 0.0, 0))
	peerB.AddImage(img)
	cluster.RegisterPeer(peerB)

	req := models.TransferRequest{
		ID:             "req-health",
		ImageName:      img.FullName(),
		ClientLocality: loc,
	}

	decision, _, err := sim.SimulatePull(req)
	if err != nil {
		t.Fatalf("SimulatePull failed: %v", err)
	}

	// Unhealthy peer must never win, regardless of raw metrics
	if decision.SelectedPeerID == "peer-a" {
		t.Fatalf("health gate violated: unhealthy peer-a was selected")
	}
	if decision.SelectedPeerID != "peer-b" {
		t.Fatalf("expected healthy peer-b to be selected, got %q", decision.SelectedPeerID)
	}

	// Crash peer-b as well -> should cleanly fallback to registry
	cluster.UpdateHealth("peer-b", models.HealthUnhealthy)
	decisionAllDown, _, err := sim.SimulatePull(req)
	if err != nil {
		t.Fatalf("SimulatePull failed: %v", err)
	}
	if !decisionAllDown.IsRegistryFallback {
		t.Errorf("expected registry fallback when all peers are unhealthy, got peer %q", decisionAllDown.SelectedPeerID)
	}
}

func TestDegradedPeerPenalty(t *testing.T) {
	cfg := config.DefaultConfig()
	engine := scoring.NewEngine(cfg.Scoring)

	loc := models.Locality{Region: "us-east", Zone: "zone-a", Rack: "rack-1"}
	img := models.ContainerImage{Name: "test", Tag: "latest"}

	// Two peers with identical telemetry snapshots
	peerHealthy := models.NewPeer("healthy", loc, models.HealthHealthy,
		models.NewTelemetry(20.0, 1000.0, 20.0, 20.0, 0.0, 0))
	peerHealthy.AddImage(img)

	peerDegraded := models.NewPeer("degraded", loc, models.HealthDegraded,
		models.NewTelemetry(20.0, 1000.0, 20.0, 20.0, 0.0, 0))
	peerDegraded.AddImage(img)

	evalHealthy := engine.EvaluatePeer(peerHealthy.CloneSnapshot(), img.FullName(), loc)
	evalDegraded := engine.EvaluatePeer(peerDegraded.CloneSnapshot(), img.FullName(), loc)

	if !evalHealthy.Eligible || !evalDegraded.Eligible {
		t.Fatalf("both peers should remain eligible (degraded peers stay eligible with penalty)")
	}

	if evalDegraded.HealthPenalty <= 0 {
		t.Errorf("expected positive health penalty for degraded peer, got %.2f", evalDegraded.HealthPenalty)
	}

	if evalDegraded.TotalScore <= evalHealthy.TotalScore {
		t.Errorf("expected degraded peer score (%.3f) to be higher (worse) than healthy peer (%.3f)",
			evalDegraded.TotalScore, evalHealthy.TotalScore)
	}
}
