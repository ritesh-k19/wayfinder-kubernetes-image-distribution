package bench

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"wayfinder/internal/config"
	"wayfinder/internal/models"
	"wayfinder/internal/scoring"
)

// equalPeersTestConfig builds a minimal config for the equal-peers scenario.
func equalPeersTestConfig(t *testing.T) Config {
	t.Helper()
	cfg := DefaultConfig()
	cfg.ExperimentID = "equal-peers-check"
	cfg.ImageFile = writeTestImage(t, 64*1024)
	cfg.Requests = 2
	cfg.Concurrency = 1
	cfg.SettleDelay = 5 * time.Millisecond
	cfg.RequestTimeout = 30 * time.Second
	cfg.Scenarios = []string{ScenarioEqualPeers}
	dir := t.TempDir()
	cfg.OutputJSON = filepath.Join(dir, "benchmark.json")
	cfg.OutputCSV = filepath.Join(dir, "benchmark.csv")
	return cfg
}

// assertProfilesEqual fails if any recorded peer condition differs between two
// peers. The equal-peers scenario must produce identical profiles on every
// field the scoring engine reads.
func assertProfilesEqual(t *testing.T, scenario string, profiles []PeerProfile) {
	t.Helper()
	if len(profiles) < 2 {
		t.Fatalf("%s: expected at least two peer profiles, got %d", scenario, len(profiles))
	}
	reference := profiles[0]
	for _, profile := range profiles[1:] {
		if profile.ResponseDelayMs != reference.ResponseDelayMs {
			t.Errorf("%s: %s latency %.3fms differs from %s %.3fms; peers must be equal",
				scenario, profile.PeerID, profile.ResponseDelayMs, reference.PeerID, reference.ResponseDelayMs)
		}
		if profile.BandwidthBytes != reference.BandwidthBytes {
			t.Errorf("%s: %s bandwidth %d differs from %s %d; peers must be equal",
				scenario, profile.PeerID, profile.BandwidthBytes, reference.PeerID, reference.BandwidthBytes)
		}
		if profile.CPUPercent != reference.CPUPercent {
			t.Errorf("%s: %s CPU %.2f differs from %s %.2f; peers must be equal",
				scenario, profile.PeerID, profile.CPUPercent, reference.PeerID, reference.CPUPercent)
		}
		if profile.MemoryPercent != reference.MemoryPercent {
			t.Errorf("%s: %s memory %.2f differs from %s %.2f; peers must be equal",
				scenario, profile.PeerID, profile.MemoryPercent, reference.PeerID, reference.MemoryPercent)
		}
		if profile.PacketLossPercent != reference.PacketLossPercent {
			t.Errorf("%s: %s packet loss %.2f differs from %s %.2f; peers must be equal",
				scenario, profile.PeerID, profile.PacketLossPercent, reference.PeerID, reference.PacketLossPercent)
		}
		if profile.MaxConcurrent != reference.MaxConcurrent {
			t.Errorf("%s: %s capacity %d differs from %s %d; peers must be equal",
				scenario, profile.PeerID, profile.MaxConcurrent, reference.PeerID, reference.MaxConcurrent)
		}
		if profile.Locality != reference.Locality {
			t.Errorf("%s: %s locality %+v differs from %s %+v; peers must be equal",
				scenario, profile.PeerID, profile.Locality, reference.PeerID, reference.Locality)
		}
		if profile.Healthy != reference.Healthy {
			t.Errorf("%s: %s healthy=%v differs from %s healthy=%v; peers must be equal",
				scenario, profile.PeerID, profile.Healthy, reference.PeerID, reference.Healthy)
		}
		if profile.HasImage != reference.HasImage {
			t.Errorf("%s: %s has_image=%v differs from %s has_image=%v; peers must be equal",
				scenario, profile.PeerID, profile.HasImage, reference.PeerID, reference.HasImage)
		}
	}
}

func TestEqualPeersScenarioCreatesGenuinelyEqualPeers(t *testing.T) {
	cfg := equalPeersTestConfig(t)

	report, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	scenario := scenarioByName(report, ScenarioEqualPeers)
	if scenario == nil {
		t.Fatal("equal-peers scenario missing from the report")
	}
	if !scenario.Executed {
		t.Fatalf("equal-peers not executed: %s", scenario.SkipReason)
	}
	if len(scenario.Profiles) != cfg.PeerCount {
		t.Fatalf("recorded %d peer profiles, want %d", len(scenario.Profiles), cfg.PeerCount)
	}

	// The core assertion: every peer condition must match.
	assertProfilesEqual(t, ScenarioEqualPeers, scenario.Profiles)

	// Guard the specific regression: the default profile staggers latency per
	// peer index, so equal peers must not keep that stagger.
	wantDelay := float64(cfg.BaselineLatency.Microseconds()) / 1000.0
	for _, profile := range scenario.Profiles {
		if profile.ResponseDelayMs != wantDelay {
			t.Errorf("%s latency = %.3fms, want the single baseline %.3fms",
				profile.PeerID, profile.ResponseDelayMs, wantDelay)
		}
		if !profile.Healthy {
			t.Errorf("%s is not healthy in equal-peers", profile.PeerID)
		}
		if !profile.HasImage {
			t.Errorf("%s does not have the image in equal-peers", profile.PeerID)
		}
	}
}

func TestEqualPeersBaselineChangesOnlyEqualPeers(t *testing.T) {
	cfg := DefaultConfig()
	r := &runner{cfg: cfg}

	// The default profile must still stagger, otherwise the other scenarios
	// would have no best and worst peer.
	skewed := make([]peerBaseline, 0, cfg.PeerCount)
	equal := make([]peerBaseline, 0, cfg.PeerCount)
	for index := 0; index < cfg.PeerCount; index++ {
		skewed = append(skewed, r.baselineFor(ScenarioRecovery, index))
		equal = append(equal, r.baselineFor(ScenarioEqualPeers, index))
	}
	if skewed[0].delay == skewed[1].delay {
		t.Fatal("the default baseline no longer staggers latency per peer index")
	}
	if skewed[0].delay != cfg.BaselineLatency {
		t.Fatalf("first peer delay = %v, want the baseline %v", skewed[0].delay, cfg.BaselineLatency)
	}

	for index := 0; index < cfg.PeerCount; index++ {
		// Every other scenario must be unaffected by the equal-peers override.
		for _, scenario := range AllScenarios() {
			if scenario == ScenarioEqualPeers {
				continue
			}
			got := r.baselineFor(scenario, index)
			if got.delay != skewed[index].delay {
				t.Errorf("%s peer %d delay = %v, want the staggered %v",
					scenario, index, got.delay, skewed[index].delay)
			}
			if got.locality != skewed[index].locality {
				t.Errorf("%s peer %d locality = %+v, want %+v",
					scenario, index, got.locality, skewed[index].locality)
			}
		}
		if equal[index].delay != cfg.BaselineLatency {
			t.Errorf("equal-peers peer %d delay = %v, want %v", index, equal[index].delay, cfg.BaselineLatency)
		}
		if equal[index].locality.Rack != "peer" {
			t.Errorf("equal-peers peer %d rack = %q, want the shared rack", index, equal[index].locality.Rack)
		}
	}
}

func TestEqualPeersProducesEqualScoringFactors(t *testing.T) {
	// The strongest statement of "equal": the scoring engine must not
	// distinguish the peers on any factor.
	cfg := equalPeersTestConfig(t)
	cfg.Scenarios = AllScenarios()
	report, err := Run(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Run() error = %v", err)
	}
	scenario := scenarioByName(report, ScenarioEqualPeers)
	if scenario == nil {
		t.Fatal("equal-peers scenario missing")
	}

	engine := scoring.NewEngine(config.DefaultConfig().Scoring)
	client := models.Locality{Region: "local", Zone: "local-zone", Rack: "client"}
	snapshots := make([]models.PeerSnapshot, 0, len(scenario.Profiles))
	for _, profile := range scenario.Profiles {
		snapshots = append(snapshots, models.PeerSnapshot{
			ID:       profile.PeerID,
			Locality: profile.Locality,
			Health:   models.HealthHealthy,
			Telemetry: models.NewTelemetry(
				0, 0, profile.CPUPercent, profile.MemoryPercent, profile.PacketLossPercent, 0,
			),
			AvailableImages: map[string]models.ContainerImage{"img": {Name: "img"}},
		})
	}

	decision := engine.SelectBestPeer(snapshots, "img", client)
	if decision.IsRegistryFallback {
		t.Fatalf("equal-peers produced a registry fallback: %s", decision.FallbackReason)
	}
	if len(decision.CandidateScores) < 2 {
		t.Fatal("expected at least two scored candidates")
	}
	reference := decision.CandidateScores[0]
	for _, breakdown := range decision.CandidateScores {
		if !breakdown.Eligible {
			t.Fatalf("peer %s is ineligible in equal-peers: %s", breakdown.PeerID, breakdown.IneligibilityReason)
		}
		if breakdown.NormalizedLatency != reference.NormalizedLatency {
			t.Errorf("%s normalized latency %v differs from %s %v",
				breakdown.PeerID, breakdown.NormalizedLatency, reference.PeerID, reference.NormalizedLatency)
		}
		if breakdown.NormalizedLoad != reference.NormalizedLoad {
			t.Errorf("%s normalized load %v differs from %s %v",
				breakdown.PeerID, breakdown.NormalizedLoad, reference.PeerID, reference.NormalizedLoad)
		}
		if breakdown.NormalizedTransfers != reference.NormalizedTransfers {
			t.Errorf("%s normalized transfers %v differs from %s %v",
				breakdown.PeerID, breakdown.NormalizedTransfers, reference.PeerID, reference.NormalizedTransfers)
		}
		if breakdown.NormalizedPacketLoss != reference.NormalizedPacketLoss {
			t.Errorf("%s normalized loss %v differs from %s %v",
				breakdown.PeerID, breakdown.NormalizedPacketLoss, reference.PeerID, reference.NormalizedPacketLoss)
		}
		if breakdown.NormalizedLocality != reference.NormalizedLocality {
			t.Errorf("%s normalized locality %v differs from %s %v",
				breakdown.PeerID, breakdown.NormalizedLocality, reference.PeerID, reference.NormalizedLocality)
		}
		if breakdown.TotalScore != reference.TotalScore {
			t.Errorf("%s total score %v differs from %s %v",
				breakdown.PeerID, breakdown.TotalScore, reference.PeerID, reference.TotalScore)
		}
	}
}
