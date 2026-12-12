package models

import "fmt"

// ScoreBreakdown details the normalized and weighted components contributing to a peer's estimated score.
type ScoreBreakdown struct {
	PeerID               string  `json:"peer_id"`
	Eligible             bool    `json:"eligible"`
	IneligibilityReason  string  `json:"ineligibility_reason,omitempty"`
	NormalizedLatency    float64 `json:"normalized_latency"`
	NormalizedLoad       float64 `json:"normalized_load"`
	NormalizedTransfers  float64 `json:"normalized_transfers"`
	NormalizedPacketLoss float64 `json:"normalized_packet_loss"`
	NormalizedLocality   float64 `json:"normalized_locality"`

	WeightedLatency    float64 `json:"weighted_latency"`
	WeightedLoad       float64 `json:"weighted_load"`
	WeightedTransfers  float64 `json:"weighted_transfers"`
	WeightedPacketLoss float64 `json:"weighted_packet_loss"`
	WeightedLocality   float64 `json:"weighted_locality"`
	HealthPenalty      float64 `json:"health_penalty"`

	TotalScore float64 `json:"total_score"` // Estimated peer selection score (lower is better)
	Reason     string  `json:"reason"`
}

func (sb ScoreBreakdown) Summary() string {
	if !sb.Eligible {
		return fmt.Sprintf("Peer %s: INELIGIBLE (%s)", sb.PeerID, sb.IneligibilityReason)
	}
	return fmt.Sprintf("Peer %s score: %.3f (lat: %.3f, load: %.3f, trans: %.3f, loss: %.3f, loc: %.3f, health_pen: %.2f)",
		sb.PeerID, sb.TotalScore, sb.WeightedLatency, sb.WeightedLoad, sb.WeightedTransfers,
		sb.WeightedPacketLoss, sb.WeightedLocality, sb.HealthPenalty)
}

// SelectionResult represents the outcome of the peer selection decision for an image pull request.
type SelectionResult struct {
	ImageRequested     string           `json:"image_requested"`
	ClientLocality     Locality         `json:"client_locality"`
	SelectedPeerID     string           `json:"selected_peer_id,omitempty"`
	IsRegistryFallback bool             `json:"is_registry_fallback"`
	FallbackReason     string           `json:"fallback_reason,omitempty"`
	SelectedScore      float64          `json:"selected_score,omitempty"`
	Reason             string           `json:"reason"`
	CandidateScores    []ScoreBreakdown `json:"candidate_scores"`
}
