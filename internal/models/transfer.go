package models

import "time"

// SourceType denotes whether a transfer came from a peer node or upstream registry.
type SourceType string

const (
	SourcePeer     SourceType = "PEER"
	SourceRegistry SourceType = "REGISTRY"
)

// TransferRequest models a container layer/image fetch initiation from a client node.
type TransferRequest struct {
	ID             string    `json:"id"`
	ImageName      string    `json:"image_name"`
	ClientNodeID   string    `json:"client_node_id"`
	ClientLocality Locality  `json:"client_locality"`
	Timestamp      time.Time `json:"timestamp"`
}

// TransferSource captures the upstream source serving the image.
type TransferSource struct {
	Type          SourceType `json:"type"`
	SourceID      string     `json:"source_id"`
	BandwidthMbps float64    `json:"bandwidth_mbps"`
	LatencyMs     float64    `json:"latency_ms"`
}

// TransferResult records the outcome and duration of a simulated image transfer.
// IMPORTANT: DurationMs represents a SYNTHETIC / SIMULATED duration model for the Phase 1 prototype.
// It must NOT be interpreted or cited as evidence of real-world Wayfinder performance.
type TransferResult struct {
	Request          TransferRequest `json:"request"`
	Source           TransferSource  `json:"source"`
	EstimatedScore   float64         `json:"estimated_score"`
	DurationMs       float64         `json:"duration_ms"` // SIMULATED transfer duration (synthetic model)
	BytesTransferred int64           `json:"bytes_transferred"`
	Success          bool            `json:"success"`
	ErrorMessage     string          `json:"error_message,omitempty"`
	CompletedAt      time.Time       `json:"completed_at"`
}
