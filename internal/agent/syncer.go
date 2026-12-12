package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"wayfinder/internal/k8s"
	"wayfinder/internal/observability"
)

const (
	defaultPollInterval   = 5 * time.Second
	defaultHTTPTimeout    = 3 * time.Second
	maxTelemetryBytes     = 2 << 20
	maxRemoteTelemetryAge = time.Minute
	// maxImagesBytes bounds an /images advertisement. A local content store
	// could in principle hold many images, so this is generous compared with the
	// telemetry limit, but it is still a bound rather than an open pipe.
	maxImagesBytes = 8 << 20
)

// Syncer periodically discovers peer agents and polls their telemetry over
// HTTP. Kubernetes remains the source of peer membership; the in-memory table
// contains the most recent point-in-time telemetry.
type Syncer struct {
	discovery    *k8s.DiscoveryService
	peerTable    *PeerTable
	metrics      *observability.WayfinderMetrics
	httpClient   *http.Client
	pollInterval time.Duration
	stopCh       chan struct{}
	stopOnce     sync.Once
}

// NewSyncer constructs a telemetry syncer.
func NewSyncer(discovery *k8s.DiscoveryService, peerTable *PeerTable, pollInterval time.Duration) *Syncer {
	if pollInterval <= 0 {
		pollInterval = defaultPollInterval
	}
	if peerTable == nil {
		peerTable = NewPeerTable()
	}
	return &Syncer{
		discovery:    discovery,
		peerTable:    peerTable,
		pollInterval: pollInterval,
		httpClient: &http.Client{
			Timeout: defaultHTTPTimeout,
		},
		stopCh: make(chan struct{}),
	}
}

// SetMetrics attaches a Prometheus registry so scrape counters and gauges
// reflect the same state as the peer table. A nil registry disables metrics.
func (s *Syncer) SetMetrics(metrics *observability.WayfinderMetrics) {
	s.metrics = metrics
}

// Start runs discovery and telemetry synchronization in a background
// goroutine. The initial pass happens immediately so the HTTP API has peers as
// soon as the agent starts.
func (s *Syncer) Start(ctx context.Context) {
	ticker := time.NewTicker(s.pollInterval)
	go func() {
		defer ticker.Stop()
		s.SyncOnce(ctx)

		for {
			select {
			case <-ctx.Done():
				return
			case <-s.stopCh:
				return
			case <-ticker.C:
				s.SyncOnce(ctx)
			}
		}
	}()
}

// Stop cleanly terminates the sync loop. It is safe to call more than once.
func (s *Syncer) Stop() {
	s.stopOnce.Do(func() { close(s.stopCh) })
}

// SyncOnce executes one discovery and telemetry refresh pass. It is exported
// to make the synchronization behavior straightforward to exercise in tests.
func (s *Syncer) SyncOnce(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.discovery == nil {
		return
	}
	if err := ctx.Err(); err != nil {
		return
	}

	passCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	peers, err := s.discovery.DiscoverPeers(passCtx)
	if err != nil {
		slog.Warn("discovery pass encountered error", "error", err)
		return
	}
	s.peerTable.PruneDiscovered(peers)
	for _, peer := range peers {
		s.peerTable.RegisterDiscovered(peer)
	}

	// Poll a bounded number of peers concurrently. This keeps one slow peer
	// from delaying all telemetry updates while avoiding a burst of requests
	// in a large cluster.
	const maxConcurrentPolls = 8
	semaphore := make(chan struct{}, maxConcurrentPolls)
	var wg sync.WaitGroup
	for _, peer := range peers {
		peer := peer
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case semaphore <- struct{}{}:
			case <-passCtx.Done():
				if ctx.Err() == nil {
					s.recordFailure(peer.NodeName, passCtx.Err())
				}
				return
			}
			defer func() { <-semaphore }()
			if err := s.PollPeer(passCtx, peer); err != nil {
				if passCtx.Err() != nil && ctx.Err() == nil {
					s.recordFailure(peer.NodeName, passCtx.Err())
				} else if passCtx.Err() == nil {
					slog.Debug("peer telemetry poll failed", "peer", peer.NodeName, "error", err)
				}
				return
			}
			// Image advertisement is polled only after telemetry succeeded, so
			// an unreachable peer costs one request rather than two. A failure
			// here is deliberately not a telemetry failure: image availability
			// is advisory at this stage and must not make a healthy peer look
			// unhealthy.
			if err := s.PollPeerImages(passCtx, peer); err != nil {
				slog.Debug("peer image poll failed", "peer", peer.NodeName, "error", err)
			}
		}()
	}
	wg.Wait()
}

// PollPeer fetches one remote telemetry document and updates the table. The
// measured request round-trip is used as the latency factor by the existing
// scoring engine.
func (s *Syncer) PollPeer(ctx context.Context, peer k8s.DiscoveredPeer) error {
	if ctx == nil {
		ctx = context.Background()
	}
	endpoint := peer.EndpointURL()
	if endpoint == "" {
		err := errors.New("peer has no pod IP")
		s.recordFailure(peer.NodeName, err)
		return err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/telemetry", nil)
	if err != nil {
		wrapped := fmt.Errorf("create telemetry request: %w", err)
		s.recordFailure(peer.NodeName, wrapped)
		return wrapped
	}

	start := time.Now()
	resp, err := s.httpClient.Do(req)
	rttMs := float64(time.Since(start).Microseconds()) / 1000.0
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		wrapped := fmt.Errorf("HTTP request failed: %w", err)
		s.recordFailure(peer.NodeName, wrapped)
		return wrapped
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		wrapped := fmt.Errorf("unexpected HTTP status %d", resp.StatusCode)
		s.recordFailure(peer.NodeName, wrapped)
		return wrapped
	}

	var snap k8s.NodeTelemetrySnapshot
	decoder := json.NewDecoder(io.LimitReader(resp.Body, maxTelemetryBytes))
	if err := decoder.Decode(&snap); err != nil {
		wrapped := fmt.Errorf("failed to decode JSON telemetry: %w", err)
		s.recordFailure(peer.NodeName, wrapped)
		return wrapped
	}
	if snap.NodeName != "" && snap.NodeName != peer.NodeName {
		wrapped := fmt.Errorf("telemetry node identity mismatch: discovered %q, response %q", peer.NodeName, snap.NodeName)
		s.recordFailure(peer.NodeName, wrapped)
		return wrapped
	}
	if !snap.CollectedAt.IsZero() && time.Since(snap.CollectedAt) > maxRemoteTelemetryAge {
		wrapped := fmt.Errorf("telemetry snapshot is stale: collected_at=%s", snap.CollectedAt.UTC().Format(time.RFC3339))
		s.recordFailure(peer.NodeName, wrapped)
		return wrapped
	}
	if snap.NodeName == "" {
		snap.NodeName = peer.NodeName
	}
	if snap.PodIP == "" {
		snap.PodIP = peer.PodIP
	}

	s.peerTable.RecordTelemetrySuccess(peer.NodeName, snap, rttMs)
	s.metrics.RecordPeerLatency(peer.NodeName, time.Duration(rttMs*float64(time.Millisecond)))
	s.metrics.SetPeersKnown(len(s.peerTable.GetAllPeers()))
	return nil
}

// recordFailure keeps the peer-table failure bookkeeping and the Prometheus
// scrape-failure counter in one place so they cannot disagree.
func (s *Syncer) recordFailure(peerNodeName string, err error) {
	s.peerTable.RecordTelemetryFailure(peerNodeName, err)
	s.metrics.RecordPeerScrapeFailure(peerNodeName)
}

// PollPeerImages fetches one peer's image advertisement and records it in the
// peer table.
//
// An older agent without a content store answers 404, which is treated as "this
// peer advertises nothing" rather than as an error, so a mixed-version cluster
// keeps working. The advertisement is recorded verbatim and never merged into
// the kubelet inventory; see PeerEntry.ContentImages for why.
func (s *Syncer) PollPeerImages(ctx context.Context, peer k8s.DiscoveredPeer) error {
	if ctx == nil {
		ctx = context.Background()
	}
	endpoint := peer.EndpointURL()
	if endpoint == "" {
		return errors.New("peer has no pod IP")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"/images", nil)
	if err != nil {
		return fmt.Errorf("create image request: %w", err)
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("image request failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode == http.StatusNotFound {
		// The peer does not run the images API. Record an empty, known set so it
		// is not permanently "unknown", and so a later selection stage sees it
		// as holding nothing rather than as a candidate.
		s.peerTable.RecordContentImages(peer.NodeName, peer.PodIP, peer.Port, map[string]ContentImage{})
		return nil
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected HTTP status %d from /images", resp.StatusCode)
	}

	var advertised ImagesResponse
	decoder := json.NewDecoder(io.LimitReader(resp.Body, maxImagesBytes))
	if err := decoder.Decode(&advertised); err != nil {
		return fmt.Errorf("failed to decode image advertisement: %w", err)
	}
	// A peer answering for a different node is not a valid advertisement.
	if advertised.Node != "" && advertised.Node != peer.NodeName {
		return fmt.Errorf("image advertisement identity mismatch: discovered %q, response %q",
			peer.NodeName, advertised.Node)
	}
	// A peer with no content store is not claiming to hold anything. Recording
	// its kubelet inventory as Wayfinder content would defeat the whole point.
	if !advertised.Complete {
		s.peerTable.RecordContentImages(peer.NodeName, peer.PodIP, peer.Port, map[string]ContentImage{})
		return nil
	}

	claims := make(map[string]ContentImage, len(advertised.Images))
	for _, record := range advertised.Images {
		// Only complete images are recorded. A peer that lists an incomplete
		// image is filtered here rather than trusted.
		if !record.Complete || record.Digest == "" {
			slog.Warn("ignoring incomplete image advertisement",
				"peer", peer.NodeName, "reference", record.Reference)
			continue
		}
		claim := ContentImage{
			Reference:    record.Reference,
			Digest:       record.Digest,
			ConfigDigest: record.ConfigDigest,
			LayerDigests: record.LayerDigests,
		}
		claims[record.Reference] = claim
		// Index by digest too, so a digest-pinned request matches without the
		// caller having to know the tag.
		claims[record.Digest] = claim
	}
	s.peerTable.RecordContentImages(peer.NodeName, peer.PodIP, peer.Port, claims)

	slog.Debug("peer images recorded",
		"peer", peer.NodeName,
		"image_count", advertised.ImageCount,
		"accepted", len(advertised.Images),
	)
	return nil
}

// pollPeerTelemetry is kept as a small internal compatibility wrapper for
// callers in this package and older tests.
func (s *Syncer) pollPeerTelemetry(ctx context.Context, peer k8s.DiscoveredPeer) {
	_ = s.PollPeer(ctx, peer)
}
