package transfer

import (
	"fmt"
	"sort"

	"wayfinder/internal/config"
	"wayfinder/internal/models"
	"wayfinder/internal/scoring"
)

// Peer is the experiment view of one Wayfinder agent peer. It combines the
// HTTP endpoint with the same telemetry shape consumed by the Phase 1 scorer.
type Peer struct {
	ID                string
	Endpoint          string
	Locality          models.Locality
	Health            models.HealthStatus
	CPUPercent        float64
	MemoryPercent     float64
	RTTMs             float64
	PacketLossPercent float64
	ImageNames        map[string]struct{}
	Server            *Server
}

// NewPeer constructs a peer that serves imageName.
func NewPeer(id, endpoint string, locality models.Locality, health models.HealthStatus, cpuPercent, memoryPercent, rttMs, packetLossPercent float64, imageName string) *Peer {
	images := make(map[string]struct{})
	if imageName != "" {
		images[imageName] = struct{}{}
	}
	return &Peer{
		ID:                id,
		Endpoint:          endpoint,
		Locality:          locality,
		Health:            health,
		CPUPercent:        cpuPercent,
		MemoryPercent:     memoryPercent,
		RTTMs:             rttMs,
		PacketLossPercent: packetLossPercent,
		ImageNames:        images,
	}
}

// SetImage adds or removes an image from the peer's experiment inventory.
func (p *Peer) SetImage(imageName string, available bool) {
	if p.ImageNames == nil {
		p.ImageNames = make(map[string]struct{})
	}
	if available {
		p.ImageNames[imageName] = struct{}{}
	} else {
		delete(p.ImageNames, imageName)
	}
}

// Available reports whether the peer can currently be attempted. The scoring
// engine still performs its normal health/image gates; this is only the
// baseline candidate filter.
func (p *Peer) Available() bool {
	if p.Endpoint == "" || (p.Health != models.HealthHealthy && p.Health != models.HealthDegraded) {
		return false
	}
	if p.Server != nil && !p.Server.Stats().Healthy {
		return false
	}
	return true
}

// ActiveTransfers returns the server's current transfer count when attached.
func (p *Peer) ActiveTransfers() int {
	if p.Server == nil {
		return 0
	}
	return p.Server.Stats().ActiveTransfers
}

// Snapshot converts the peer into the existing Phase 1 model type.
func (p *Peer) Snapshot(imageName string) models.PeerSnapshot {
	health := p.Health
	if p.Server != nil && !p.Server.Stats().Healthy {
		health = models.HealthUnhealthy
	}
	images := make(map[string]models.ContainerImage, len(p.ImageNames))
	for name := range p.ImageNames {
		images[name] = models.ContainerImage{Name: name}
	}
	return models.PeerSnapshot{
		ID:       p.ID,
		Locality: p.Locality,
		Health:   health,
		Telemetry: models.NewTelemetry(
			p.RTTMs,
			1000.0, // bandwidth is not a Phase 2 scoring factor
			p.CPUPercent,
			p.MemoryPercent,
			p.PacketLossPercent,
			p.ActiveTransfers(),
		),
		AvailableImages: images,
	}
}

// RankedPeer is a candidate ordered by the existing scoring engine.
type RankedPeer struct {
	Peer  *Peer
	Score models.ScoreBreakdown
}

// RankWayfinder evaluates all peers through the existing scoring engine. It
// does not duplicate the normalization or weighted-score formula.
func RankWayfinder(engine *scoring.Engine, peers []*Peer, imageName string, clientLocality models.Locality) ([]RankedPeer, models.SelectionResult) {
	if engine == nil {
		defaults := config.DefaultConfig()
		engine = scoring.NewEngine(defaults.Scoring)
	}
	snapshots := make([]models.PeerSnapshot, 0, len(peers))
	byID := make(map[string]*Peer, len(peers))
	for _, peer := range peers {
		if peer == nil {
			continue
		}
		snapshots = append(snapshots, peer.Snapshot(imageName))
		byID[peer.ID] = peer
	}
	decision := engine.SelectBestPeer(snapshots, imageName, clientLocality)
	byBreakdown := make(map[string]models.ScoreBreakdown, len(decision.CandidateScores))
	for _, breakdown := range decision.CandidateScores {
		byBreakdown[breakdown.PeerID] = breakdown
	}
	ranked := make([]RankedPeer, 0, len(byID))
	for id, peer := range byID {
		breakdown, ok := byBreakdown[id]
		if !ok || !breakdown.Eligible {
			continue
		}
		ranked = append(ranked, RankedPeer{Peer: peer, Score: breakdown})
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].Score.TotalScore == ranked[j].Score.TotalScore {
			return ranked[i].Peer.ID < ranked[j].Peer.ID
		}
		return ranked[i].Score.TotalScore < ranked[j].Score.TotalScore
	})
	return ranked, decision
}

// RankBaseline returns first-order or random available peers. The random
// source is owned by the caller and must be protected when used concurrently.
func RankBaseline(peers []*Peer, order string, random func(int) int) []*Peer {
	available := make([]*Peer, 0, len(peers))
	for _, peer := range peers {
		if peer != nil && peer.Available() {
			available = append(available, peer)
		}
	}
	if order == "random" && random != nil && len(available) > 1 {
		// Fisher-Yates using the caller-provided random index function.
		for i := len(available) - 1; i > 0; i-- {
			j := random(i + 1)
			if j < 0 || j > i {
				j = i
			}
			available[i], available[j] = available[j], available[i]
		}
	}
	return available
}

func validateImage(imageName string) error {
	if imageName == "" {
		return fmt.Errorf("image name is required")
	}
	return nil
}
