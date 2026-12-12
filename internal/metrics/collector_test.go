package metrics

import (
	"testing"
	"time"

	"wayfinder/internal/models"
)

func TestMetricsCollector(t *testing.T) {
	c := NewCollector()

	// Record peer decision
	sel1 := models.SelectionResult{
		ImageRequested:     "ubuntu:24.04",
		SelectedPeerID:     "peer-1",
		IsRegistryFallback: false,
		SelectedScore:      1.25,
		Reason:             "lower estimated peer selection score",
	}
	c.RecordDecision(sel1)

	// Record transfer
	t1 := models.TransferResult{
		Request: models.TransferRequest{
			ID:        "req-1",
			ImageName: "ubuntu:24.04",
		},
		Source: models.TransferSource{
			Type:     models.SourcePeer,
			SourceID: "peer-1",
		},
		DurationMs:       150.0,
		BytesTransferred: 50 * 1024 * 1024,
		Success:          true,
		CompletedAt:      time.Now(),
	}
	c.RecordTransfer(t1)

	// Record fallback decision
	selFallback := models.SelectionResult{
		ImageRequested:     "alpine:3.20",
		IsRegistryFallback: true,
		FallbackReason:     "no eligible peers",
		Reason:             "Fallback to central registry: no eligible peers",
	}
	c.RecordDecision(selFallback)

	summary := c.GetSummary()
	if summary.TotalRequests != 2 {
		t.Errorf("expected 2 total requests, got %d", summary.TotalRequests)
	}
	if summary.PeerHits != 1 {
		t.Errorf("expected 1 peer hit, got %d", summary.PeerHits)
	}
	if summary.RegistryFallbacks != 1 {
		t.Errorf("expected 1 fallback, got %d", summary.RegistryFallbacks)
	}
	if summary.PeerHitRatio != 0.5 {
		t.Errorf("expected 0.5 hit ratio, got %f", summary.PeerHitRatio)
	}
	if summary.SelectionsByPeer["peer-1"] != 1 {
		t.Errorf("expected peer-1 selection count 1, got %d", summary.SelectionsByPeer["peer-1"])
	}
	if summary.FallbackReasons["no eligible peers"] != 1 {
		t.Errorf("expected fallback reason count 1, got %d", summary.FallbackReasons["no eligible peers"])
	}

	formatted := summary.Format()
	if len(formatted) == 0 {
		t.Errorf("expected non-empty formatted summary")
	}
}
