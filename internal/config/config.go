package config

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
)

// WeightsConfig holds the experimental baseline weights for peer evaluation.
// NOTE: These weights are configurable experimental baseline values, not scientifically established constants.
type WeightsConfig struct {
	Latency    float64 `json:"latency"`
	Load       float64 `json:"load"`
	Transfers  float64 `json:"transfers"`
	PacketLoss float64 `json:"packet_loss"`
	Locality   float64 `json:"locality"`
}

// NormalizationConfig defines the reference scales for normalizing raw telemetry metrics to [0, 1].
type NormalizationConfig struct {
	MaxReferenceLatencyMs     float64 `json:"max_reference_latency_ms"`
	MaxReferenceTransfers     int     `json:"max_reference_transfers"`
	MaxReferencePacketLossPct float64 `json:"max_reference_packet_loss_pct"`
}

// HealthPenaltiesConfig defines penalty offsets for degraded peer states.
type HealthPenaltiesConfig struct {
	DegradedPenalty float64 `json:"degraded_penalty"`
}

// ScoringConfig wraps the complete scoring parameter set.
type ScoringConfig struct {
	Weights                WeightsConfig         `json:"weights"`
	Normalization          NormalizationConfig   `json:"normalization"`
	HealthPenalties        HealthPenaltiesConfig `json:"health_penalties"`
	FallbackThresholdScore float64               `json:"fallback_threshold_score"`
}

// RegistryConfig holds settings for the upstream central image registry.
type RegistryConfig struct {
	Name          string  `json:"name"`
	LatencyMs     float64 `json:"latency_ms"`
	BandwidthMbps float64 `json:"bandwidth_mbps"`
}

// Config represents the top-level configuration for Wayfinder.
type Config struct {
	Scoring  ScoringConfig  `json:"scoring"`
	Registry RegistryConfig `json:"registry"`
}

// DefaultConfig returns safe baseline configuration values.
func DefaultConfig() Config {
	return Config{
		Scoring: ScoringConfig{
			Weights: WeightsConfig{
				Latency:    1.0,
				Load:       0.8,
				Transfers:  1.2,
				PacketLoss: 1.5,
				Locality:   0.5,
			},
			Normalization: NormalizationConfig{
				MaxReferenceLatencyMs:     200.0,
				MaxReferenceTransfers:     10,
				MaxReferencePacketLossPct: 20.0,
			},
			HealthPenalties: HealthPenaltiesConfig{
				DegradedPenalty: 2.0,
			},
			FallbackThresholdScore: 10.0,
		},
		Registry: RegistryConfig{
			Name:          "registry.k8s.io (upstream)",
			LatencyMs:     120.0,
			BandwidthMbps: 50.0,
		},
	}
}

// LoadConfig reads configuration from a JSON file, falling back to defaults for unspecified values.
func LoadConfig(filePath string) (*Config, error) {
	cfg := DefaultConfig()
	data, err := os.ReadFile(filePath)
	if err != nil {
		return nil, fmt.Errorf("failed to read config file %q: %w", filePath, err)
	}

	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("failed to parse config JSON in %q: %w", filePath, err)
	}

	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("invalid configuration: %w", err)
	}

	return &cfg, nil
}

// Validate checks for invalid or degenerate configuration options.
func (c *Config) Validate() error {
	if c == nil {
		return fmt.Errorf("configuration must not be nil")
	}

	if err := validatePositive("max_reference_latency_ms", c.Scoring.Normalization.MaxReferenceLatencyMs); err != nil {
		return err
	}
	if c.Scoring.Normalization.MaxReferenceTransfers <= 0 {
		return fmt.Errorf("max_reference_transfers must be positive")
	}
	if err := validatePositive("max_reference_packet_loss_pct", c.Scoring.Normalization.MaxReferencePacketLossPct); err != nil {
		return err
	}

	weights := []struct {
		name  string
		value float64
	}{
		{"latency weight", c.Scoring.Weights.Latency},
		{"load weight", c.Scoring.Weights.Load},
		{"transfers weight", c.Scoring.Weights.Transfers},
		{"packet_loss weight", c.Scoring.Weights.PacketLoss},
		{"locality weight", c.Scoring.Weights.Locality},
	}
	for _, weight := range weights {
		if err := validateNonNegative(weight.name, weight.value); err != nil {
			return err
		}
	}
	if err := validateNonNegative("degraded_penalty", c.Scoring.HealthPenalties.DegradedPenalty); err != nil {
		return err
	}
	if err := validateNonNegative("fallback_threshold_score", c.Scoring.FallbackThresholdScore); err != nil {
		return err
	}
	if err := validateNonNegative("registry latency_ms", c.Registry.LatencyMs); err != nil {
		return err
	}
	if err := validatePositive("registry bandwidth_mbps", c.Registry.BandwidthMbps); err != nil {
		return err
	}
	return nil
}

func validatePositive(name string, value float64) error {
	if math.IsNaN(value) || math.IsInf(value, 0) || value <= 0 {
		return fmt.Errorf("%s must be a finite positive number", name)
	}
	return nil
}

func validateNonNegative(name string, value float64) error {
	if math.IsNaN(value) || math.IsInf(value, 0) || value < 0 {
		return fmt.Errorf("%s must be a finite non-negative number", name)
	}
	return nil
}
