package scoring

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"wayfinder/internal/config"
	"wayfinder/internal/models"
)

// Engine implements the configurable, multi-factor, lower-is-better peer scoring algorithm.
type Engine struct {
	cfg config.ScoringConfig
}

// NewEngine creates a scoring engine configured with the given scoring parameters.
func NewEngine(cfg config.ScoringConfig) *Engine {
	return &Engine{
		cfg: cfg,
	}
}

// EvaluatePeer computes the score breakdown for a single candidate peer.
// Evaluates Eligibility Gates first (image presence and health status).
func (e *Engine) EvaluatePeer(peer models.PeerSnapshot, imageName string, clientLocality models.Locality) models.ScoreBreakdown {
	// Gate 1: Image availability
	if !peer.HasImage(imageName) {
		return models.ScoreBreakdown{
			PeerID:              peer.ID,
			Eligible:            false,
			IneligibilityReason: fmt.Sprintf("image %q not present on node", imageName),
			TotalScore:          math.MaxFloat64,
		}
	}

	// Gate 2: Peer health status
	if peer.Health == models.HealthUnhealthy {
		return models.ScoreBreakdown{
			PeerID:              peer.ID,
			Eligible:            false,
			IneligibilityReason: "node health status is UNHEALTHY",
			TotalScore:          math.MaxFloat64,
		}
	}
	if peer.Health != models.HealthHealthy && peer.Health != models.HealthDegraded {
		return models.ScoreBreakdown{
			PeerID:              peer.ID,
			Eligible:            false,
			IneligibilityReason: fmt.Sprintf("unknown node health status %q", peer.Health),
			TotalScore:          math.MaxFloat64,
		}
	}

	// Health penalty (Degraded nodes remain eligible as last resort, but are penalized)
	var healthPenalty float64
	if peer.Health == models.HealthDegraded {
		healthPenalty = e.cfg.HealthPenalties.DegradedPenalty
	}

	t := peer.Telemetry

	// Step 1: Normalize heterogeneous telemetry factors to comparable [0.0, 1.0] ranges
	normLat := e.normalizeLatency(t.LatencyMs)
	normLoad := e.normalizeLoad(t.CPUPercent, t.MemoryPercent)
	normTransfers := e.normalizeTransfers(t.ActiveTransfers)
	normLoss := e.normalizePacketLoss(t.PacketLossPercent)
	normLocality := e.normalizeLocality(peer.Locality, clientLocality)

	// Step 2: Apply configurable experimental baseline weights
	w := e.cfg.Weights
	weightedLat := w.Latency * normLat
	weightedLoad := w.Load * normLoad
	weightedTransfers := w.Transfers * normTransfers
	weightedLoss := w.PacketLoss * normLoss
	weightedLocality := w.Locality * normLocality

	// Step 3: Compute total estimated peer selection score (lower is better)
	totalScore := weightedLat + weightedLoad + weightedTransfers + weightedLoss + weightedLocality + healthPenalty

	return models.ScoreBreakdown{
		PeerID:               peer.ID,
		Eligible:             true,
		NormalizedLatency:    normLat,
		NormalizedLoad:       normLoad,
		NormalizedTransfers:  normTransfers,
		NormalizedPacketLoss: normLoss,
		NormalizedLocality:   normLocality,
		WeightedLatency:      weightedLat,
		WeightedLoad:         weightedLoad,
		WeightedTransfers:    weightedTransfers,
		WeightedPacketLoss:   weightedLoss,
		WeightedLocality:     weightedLocality,
		HealthPenalty:        healthPenalty,
		TotalScore:           totalScore,
	}
}

// SelectBestPeer evaluates all candidate peers and selects the one with the lowest estimated score.
// If no eligible peers exist or if the best score exceeds the fallback threshold, it indicates fallback.
func (e *Engine) SelectBestPeer(peers []models.PeerSnapshot, imageName string, clientLocality models.Locality) models.SelectionResult {
	result := models.SelectionResult{
		ImageRequested:  imageName,
		ClientLocality:  clientLocality,
		CandidateScores: make([]models.ScoreBreakdown, 0, len(peers)),
	}

	var eligibleScores []models.ScoreBreakdown

	for _, peer := range peers {
		breakdown := e.EvaluatePeer(peer, imageName, clientLocality)
		result.CandidateScores = append(result.CandidateScores, breakdown)
		if breakdown.Eligible {
			eligibleScores = append(eligibleScores, breakdown)
		}
	}

	// Sort eligible scores ascending (lower score is better)
	sort.Slice(eligibleScores, func(i, j int) bool {
		return eligibleScores[i].TotalScore < eligibleScores[j].TotalScore
	})

	if len(eligibleScores) == 0 {
		result.IsRegistryFallback = true
		result.FallbackReason = "no eligible peers available (missing image or unhealthy nodes)"
		result.Reason = "Fallback to central registry: " + result.FallbackReason
		return result
	}

	best := eligibleScores[0]

	// Check if best score exceeds fallback threshold (if configured)
	if e.cfg.FallbackThresholdScore > 0 && best.TotalScore > e.cfg.FallbackThresholdScore {
		result.IsRegistryFallback = true
		result.FallbackReason = fmt.Sprintf("best peer score (%.3f) exceeded fallback threshold (%.3f)", best.TotalScore, e.cfg.FallbackThresholdScore)
		result.Reason = "Fallback to central registry: " + result.FallbackReason
		return result
	}

	result.SelectedPeerID = best.PeerID
	result.SelectedScore = best.TotalScore
	result.IsRegistryFallback = false
	result.Reason = e.generateSelectionReason(best, eligibleScores)

	return result
}

// Normalization functions
func (e *Engine) normalizeLatency(latencyMs float64) float64 {
	ref := e.cfg.Normalization.MaxReferenceLatencyMs
	if ref <= 0 {
		ref = 200.0
	}
	return clamp(latencyMs/ref, 0.0, 1.0)
}

func (e *Engine) normalizeLoad(cpuPercent, memPercent float64) float64 {
	// Average CPU and Memory utilization as composite load, normalized to [0, 1]
	composite := (cpuPercent*0.5 + memPercent*0.5) / 100.0
	return clamp(composite, 0.0, 1.0)
}

func (e *Engine) normalizeTransfers(transfers int) float64 {
	ref := float64(e.cfg.Normalization.MaxReferenceTransfers)
	if ref <= 0 {
		ref = 10.0
	}
	return clamp(float64(transfers)/ref, 0.0, 1.0)
}

func (e *Engine) normalizePacketLoss(lossPercent float64) float64 {
	ref := e.cfg.Normalization.MaxReferencePacketLossPct
	if ref <= 0 {
		ref = 20.0
	}
	return clamp(lossPercent/ref, 0.0, 1.0)
}

func (e *Engine) normalizeLocality(peerLoc, clientLoc models.Locality) float64 {
	return clamp(peerLoc.LocalityDistance(clientLoc), 0.0, 1.0)
}

// generateSelectionReason constructs a human-readable explanation of why this peer scored best.
func (e *Engine) generateSelectionReason(winner models.ScoreBreakdown, candidates []models.ScoreBreakdown) string {
	if len(candidates) == 1 {
		return fmt.Sprintf("lower estimated peer selection score (sole eligible candidate with score %.3f)", winner.TotalScore)
	}

	var advantages []string

	// Compare winner against the runner-up
	runnerUp := candidates[1]
	if winner.WeightedLatency < runnerUp.WeightedLatency {
		advantages = append(advantages, "lower latency")
	}
	if winner.WeightedLoad < runnerUp.WeightedLoad {
		advantages = append(advantages, "lower host load")
	}
	if winner.WeightedTransfers < runnerUp.WeightedTransfers {
		advantages = append(advantages, "fewer active transfers")
	}
	if winner.WeightedPacketLoss < runnerUp.WeightedPacketLoss {
		advantages = append(advantages, "lower packet loss")
	}
	if winner.WeightedLocality < runnerUp.WeightedLocality {
		advantages = append(advantages, "closer topological locality")
	}
	if winner.HealthPenalty < runnerUp.HealthPenalty {
		advantages = append(advantages, "superior health status")
	}

	if len(advantages) == 0 {
		return fmt.Sprintf("lower estimated peer selection score (total score: %.3f vs runner-up: %.3f)", winner.TotalScore, runnerUp.TotalScore)
	}

	return fmt.Sprintf("lower estimated peer selection score (%s)", strings.Join(advantages, ", "))
}

func clamp(val, min, max float64) float64 {
	if val < min {
		return min
	}
	if val > max {
		return max
	}
	return val
}
