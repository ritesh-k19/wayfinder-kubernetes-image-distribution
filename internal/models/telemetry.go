package models

import "time"

// Telemetry holds dynamic point-in-time runtime metrics for a node/peer.
type Telemetry struct {
	LatencyMs         float64   `json:"latency_ms"`
	BandwidthMbps     float64   `json:"bandwidth_mbps"`
	CPUPercent        float64   `json:"cpu_percent"`
	MemoryPercent     float64   `json:"memory_percent"`
	PacketLossPercent float64   `json:"packet_loss_percent"`
	ActiveTransfers   int       `json:"active_transfers"`
	LastUpdated       time.Time `json:"last_updated"`
}

// NewTelemetry initializes a Telemetry snapshot with validation.
func NewTelemetry(latencyMs, bwMbps, cpu, mem, loss float64, activeTransfers int) Telemetry {
	if cpu < 0 {
		cpu = 0
	} else if cpu > 100 {
		cpu = 100
	}
	if mem < 0 {
		mem = 0
	} else if mem > 100 {
		mem = 100
	}
	if loss < 0 {
		loss = 0
	} else if loss > 100 {
		loss = 100
	}
	if latencyMs < 0 {
		latencyMs = 0
	}
	if bwMbps < 0 {
		bwMbps = 0
	}
	if activeTransfers < 0 {
		activeTransfers = 0
	}

	return Telemetry{
		LatencyMs:         latencyMs,
		BandwidthMbps:     bwMbps,
		CPUPercent:        cpu,
		MemoryPercent:     mem,
		PacketLossPercent: loss,
		ActiveTransfers:   activeTransfers,
		LastUpdated:       time.Now(),
	}
}
