package config

import (
	"math"
	"os"
	"path/filepath"
	"testing"
)

func TestDefaultConfig(t *testing.T) {
	cfg := DefaultConfig()
	if err := cfg.Validate(); err != nil {
		t.Fatalf("default config failed validation: %v", err)
	}

	if cfg.Scoring.Weights.Latency <= 0 {
		t.Errorf("expected positive latency weight, got %v", cfg.Scoring.Weights.Latency)
	}
}

func TestLoadConfig(t *testing.T) {
	// Create temporary config file
	tmpDir := t.TempDir()
	configPath := filepath.Join(tmpDir, "test_config.json")
	content := `{
		"scoring": {
			"weights": {
				"latency": 2.5,
				"load": 1.0,
				"transfers": 1.0,
				"packet_loss": 1.0,
				"locality": 0.5
			},
			"normalization": {
				"max_reference_latency_ms": 300.0,
				"max_reference_transfers": 15,
				"max_reference_packet_loss_pct": 25.0
			},
			"health_penalties": {
				"degraded_penalty": 3.0
			},
			"fallback_threshold_score": 8.0
		},
		"registry": {
			"name": "custom.registry.io",
			"latency_ms": 100.0,
			"bandwidth_mbps": 75.0
		}
	}`

	if err := os.WriteFile(configPath, []byte(content), 0644); err != nil {
		t.Fatalf("failed to write test config: %v", err)
	}

	cfg, err := LoadConfig(configPath)
	if err != nil {
		t.Fatalf("LoadConfig failed: %v", err)
	}

	if cfg.Scoring.Weights.Latency != 2.5 {
		t.Errorf("expected latency weight 2.5, got %v", cfg.Scoring.Weights.Latency)
	}
	if cfg.Scoring.Normalization.MaxReferenceLatencyMs != 300.0 {
		t.Errorf("expected max ref latency 300.0, got %v", cfg.Scoring.Normalization.MaxReferenceLatencyMs)
	}
	if cfg.Registry.Name != "custom.registry.io" {
		t.Errorf("expected registry name custom.registry.io, got %v", cfg.Registry.Name)
	}
}

func TestInvalidConfig(t *testing.T) {
	cfg := DefaultConfig()
	cfg.Scoring.Normalization.MaxReferenceLatencyMs = -10.0
	if err := cfg.Validate(); err == nil {
		t.Errorf("expected validation error for negative max_reference_latency_ms")
	}
}

func TestValidateRejectsInvalidScoringValues(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*Config)
	}{
		{"negative weight", func(cfg *Config) { cfg.Scoring.Weights.Load = -1 }},
		{"non-finite weight", func(cfg *Config) { cfg.Scoring.Weights.Latency = math.Inf(1) }},
		{"negative degraded penalty", func(cfg *Config) { cfg.Scoring.HealthPenalties.DegradedPenalty = -1 }},
		{"negative fallback threshold", func(cfg *Config) { cfg.Scoring.FallbackThresholdScore = -1 }},
		{"negative registry latency", func(cfg *Config) { cfg.Registry.LatencyMs = -1 }},
		{"non-finite registry bandwidth", func(cfg *Config) { cfg.Registry.BandwidthMbps = math.NaN() }},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			cfg := DefaultConfig()
			test.mutate(&cfg)
			if err := cfg.Validate(); err == nil {
				t.Fatal("expected validation error")
			}
		})
	}
}
