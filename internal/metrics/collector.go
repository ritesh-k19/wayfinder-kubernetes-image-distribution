package metrics

import (
	"fmt"
	"strings"
	"sync"

	"wayfinder/internal/models"
)

// Collector records and aggregates telemetry, peer selections, and transfer performance.
type Collector struct {
	mu                      sync.RWMutex
	TotalRequests           int
	PeerHits                int
	RegistryFallbacks       int
	SelectionsByPeer        map[string]int
	TotalBytesTransferred   int64
	TotalTransferDurationMs float64
	FallbackReasons         map[string]int
}

// NewCollector creates an initialized metrics collector.
func NewCollector() *Collector {
	return &Collector{
		SelectionsByPeer: make(map[string]int),
		FallbackReasons:  make(map[string]int),
	}
}

// RecordDecision logs a peer selection decision.
func (c *Collector) RecordDecision(sel models.SelectionResult) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.TotalRequests++
	if sel.IsRegistryFallback {
		c.RegistryFallbacks++
		c.FallbackReasons[sel.FallbackReason]++
	} else {
		c.PeerHits++
		c.SelectionsByPeer[sel.SelectedPeerID]++
	}
}

// RecordTransfer logs the completion of a simulated image transfer.
func (c *Collector) RecordTransfer(res models.TransferResult) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.TotalBytesTransferred += res.BytesTransferred
	c.TotalTransferDurationMs += res.DurationMs
}

// Summary generates an immutable snapshot of current metrics.
type Summary struct {
	TotalRequests         int            `json:"total_requests"`
	PeerHits              int            `json:"peer_hits"`
	RegistryFallbacks     int            `json:"registry_fallbacks"`
	PeerHitRatio          float64        `json:"peer_hit_ratio"`
	SelectionsByPeer      map[string]int `json:"selections_by_peer"`
	TotalBytesTransferred int64          `json:"total_bytes_transferred"`
	AverageDurationMs     float64        `json:"average_duration_ms"`
	FallbackReasons       map[string]int `json:"fallback_reasons"`
}

// GetSummary returns the current metrics summary.
func (c *Collector) GetSummary() Summary {
	c.mu.RLock()
	defer c.mu.RUnlock()

	selections := make(map[string]int, len(c.SelectionsByPeer))
	for k, v := range c.SelectionsByPeer {
		selections[k] = v
	}
	reasons := make(map[string]int, len(c.FallbackReasons))
	for k, v := range c.FallbackReasons {
		reasons[k] = v
	}

	var hitRatio float64
	if c.TotalRequests > 0 {
		hitRatio = float64(c.PeerHits) / float64(c.TotalRequests)
	}

	var avgDuration float64
	if c.TotalRequests > 0 {
		avgDuration = c.TotalTransferDurationMs / float64(c.TotalRequests)
	}

	return Summary{
		TotalRequests:         c.TotalRequests,
		PeerHits:              c.PeerHits,
		RegistryFallbacks:     c.RegistryFallbacks,
		PeerHitRatio:          hitRatio,
		SelectionsByPeer:      selections,
		TotalBytesTransferred: c.TotalBytesTransferred,
		AverageDurationMs:     avgDuration,
		FallbackReasons:       reasons,
	}
}

// Format formats the summary into a readable string.
func (s Summary) Format() string {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Total Requests: %d | Peer Hits: %d (%.1f%%) | Fallbacks: %d\n",
		s.TotalRequests, s.PeerHits, s.PeerHitRatio*100, s.RegistryFallbacks))

	sb.WriteString("Selections by Peer: ")
	if len(s.SelectionsByPeer) == 0 {
		sb.WriteString("None")
	} else {
		var parts []string
		for peer, count := range s.SelectionsByPeer {
			parts = append(parts, fmt.Sprintf("%s=%d", peer, count))
		}
		sb.WriteString(strings.Join(parts, ", "))
	}
	sb.WriteString("\n")

	if s.RegistryFallbacks > 0 {
		sb.WriteString("Fallback Reasons: ")
		var reasons []string
		for r, count := range s.FallbackReasons {
			reasons = append(reasons, fmt.Sprintf("%q: %d", r, count))
		}
		sb.WriteString(strings.Join(reasons, "; "))
		sb.WriteString("\n")
	}

	sb.WriteString(fmt.Sprintf("Data Transferred (SIMULATED): %.2f MB | Avg SIMULATED Transfer Duration: %.1f ms\n",
		float64(s.TotalBytesTransferred)/(1024*1024), s.AverageDurationMs))
	sb.WriteString("[NOTE] All transfer durations are purely SYNTHETIC / SIMULATED for prototype modeling and must NOT be used as evidence of Wayfinder performance.")

	return sb.String()
}
