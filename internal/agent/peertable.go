package agent

import (
	"errors"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"wayfinder/internal/k8s"
	"wayfinder/internal/models"
)

const (
	maxConsecutivePeerFailures = 3
	defaultPeerTelemetryMaxAge = 15 * time.Second
)

var errUnknownPeerFailure = errors.New("peer telemetry failure")

// PeerEntry is an in-memory record of a discovered Wayfinder peer node.
type PeerEntry struct {
	NodeName            string                           `json:"node_name"`
	PodName             string                           `json:"pod_name,omitempty"`
	PodUID              string                           `json:"pod_uid,omitempty"`
	PodIP               string                           `json:"pod_ip"`
	Port                int                              `json:"port"`
	Locality            models.Locality                  `json:"locality"`
	Health              models.HealthStatus              `json:"health"`
	CPUPercent          float64                          `json:"cpu_percent"`
	MemoryPercent       float64                          `json:"memory_percent"`
	ActiveTransfers     int                              `json:"active_transfers"`
	InterAgentHTTPRTTMs float64                          `json:"inter_agent_http_rtt_ms"`
	AvailableImages     map[string]models.ContainerImage `json:"available_images"`
	// ContentImages is the set of images the peer reported from its own
	// verified Wayfinder content store, keyed by "repository:tag" and by
	// manifest digest.
	//
	// It is deliberately kept separate from AvailableImages, which is the
	// kubelet's inventory. The two answer different questions with different
	// trust levels: AvailableImages is whatever the kubelet claims to have
	// unpacked, whereas ContentImages is content this project imported and
	// verified the digest of. Merging them would make "the peer can serve these
	// bytes" indistinguishable from "the kubelet mentioned this name".
	ContentImages map[string]ContentImage `json:"content_images,omitempty"`
	// ContentImagesKnown records whether a /images poll has ever succeeded for
	// this peer, so an empty ContentImages map can be told apart from a peer that
	// was never asked.
	ContentImagesKnown  bool      `json:"content_images_known"`
	ContentImagesSynced time.Time `json:"content_images_synced,omitempty"`
	LastDiscovered      time.Time `json:"last_discovered"`
	LastScraped         time.Time `json:"last_scraped"`
	ConsecutiveFailures int       `json:"consecutive_failures"`
	LastError           string    `json:"last_error,omitempty"`
	Ready               bool      `json:"ready"`
	PodReadyKnown       bool      `json:"pod_ready_known"`
	NodeReady           bool      `json:"node_ready"`
}

// ContentImage is one image a peer holds as verified Wayfinder content.
type ContentImage struct {
	// Reference is "repository:tag", the form a request is matched against.
	Reference string `json:"reference"`
	// Digest is the manifest digest, which is the image's immutable identity.
	Digest string `json:"digest"`
	// ConfigDigest and LayerDigests make the claim checkable without
	// transferring content.
	ConfigDigest string   `json:"config_digest,omitempty"`
	LayerDigests []string `json:"layer_digests,omitempty"`
}

// PeerTable is a thread-safe in-memory peer table. It deliberately does not
// persist cluster state: Kubernetes supplies discovery and each poll refreshes
// the volatile telemetry entries.
type PeerTable struct {
	mu              sync.RWMutex
	peers           map[string]*PeerEntry
	maxTelemetryAge time.Duration
}

// NewPeerTable constructs an empty peer table.
func NewPeerTable() *PeerTable {
	return &PeerTable{
		peers:           make(map[string]*PeerEntry),
		maxTelemetryAge: defaultPeerTelemetryMaxAge,
	}
}

// SetMaxTelemetryAge changes the maximum age of a peer scrape before it is
// excluded from selection. Values <= 0 restore the default.
func (pt *PeerTable) SetMaxTelemetryAge(age time.Duration) {
	pt.mu.Lock()
	defer pt.mu.Unlock()
	if age <= 0 {
		age = defaultPeerTelemetryMaxAge
	}
	pt.maxTelemetryAge = age
}

// RegisterDiscovered adds or updates a peer from the Kubernetes API. A newly
// discovered peer is not eligible for scoring until its first successful
// telemetry poll, as enforced by ToPeerSnapshots.
func (pt *PeerTable) RegisterDiscovered(dp k8s.DiscoveredPeer) {
	now := time.Now().UTC()
	pt.mu.Lock()
	defer pt.mu.Unlock()

	entry, exists := pt.peers[dp.NodeName]
	if !exists {
		entry = &PeerEntry{
			NodeName:        dp.NodeName,
			PodName:         dp.PodName,
			PodUID:          dp.PodUID,
			PodIP:           dp.PodIP,
			Port:            dp.Port,
			Health:          models.HealthHealthy,
			Locality:        models.Locality{Region: "default-region", Zone: "default-zone", Rack: dp.NodeName},
			AvailableImages: make(map[string]models.ContainerImage),
			LastDiscovered:  now,
			Ready:           dp.Ready,
			PodReadyKnown:   true,
		}
		pt.peers[dp.NodeName] = entry
		slog.Info("peer discovered",
			"peer", dp.NodeName,
			"node", dp.NodeName,
			"pod", dp.PodName,
			"pod_ip", dp.PodIP,
			"port", dp.Port,
		)
		return
	}

	identityChanged := (entry.PodUID != "" && dp.PodUID != "" && entry.PodUID != dp.PodUID) ||
		(entry.PodName != "" && dp.PodName != "" && entry.PodName != dp.PodName) ||
		(entry.PodIP != "" && dp.PodIP != "" && entry.PodIP != dp.PodIP)
	if identityChanged {
		entry.LastScraped = time.Time{}
		entry.AvailableImages = make(map[string]models.ContainerImage)
		// A replaced pod is a different content store, so its image
		// advertisement cannot be inherited from the pod it replaced.
		entry.ContentImages = make(map[string]ContentImage)
		entry.ContentImagesKnown = false
		entry.ContentImagesSynced = time.Time{}
		entry.Health = models.HealthHealthy
		entry.CPUPercent = 0
		entry.MemoryPercent = 0
		entry.ActiveTransfers = 0
		entry.InterAgentHTTPRTTMs = 0
		entry.ConsecutiveFailures = 0
		entry.LastError = ""
		entry.NodeReady = false
	}
	entry.PodName = dp.PodName
	entry.PodUID = dp.PodUID
	entry.PodIP = dp.PodIP
	entry.Port = dp.Port
	entry.LastDiscovered = now
	entry.Ready = dp.Ready
	entry.PodReadyKnown = true
	if identityChanged {
		slog.Info("peer discovered",
			"peer", dp.NodeName,
			"node", dp.NodeName,
			"pod", dp.PodName,
			"pod_ip", dp.PodIP,
			"port", dp.Port,
			"reason", "pod_replaced",
		)
	}
}

// RecordTelemetrySuccess updates peer telemetry and records the measured
// inter-agent HTTP RTT.
func (pt *PeerTable) RecordTelemetrySuccess(nodeName string, snap k8s.NodeTelemetrySnapshot, rttMs float64) {
	if nodeName == "" {
		nodeName = snap.NodeName
	}
	if nodeName == "" {
		return
	}
	if rttMs < 0 {
		rttMs = 0
	}

	pt.mu.Lock()
	defer pt.mu.Unlock()

	entry, exists := pt.peers[nodeName]
	if !exists {
		entry = &PeerEntry{
			NodeName:        nodeName,
			PodIP:           snap.PodIP,
			Port:            8080,
			AvailableImages: make(map[string]models.ContainerImage),
			Ready:           true,
			PodReadyKnown:   true,
		}
		pt.peers[nodeName] = entry
	}
	if snap.PodIP != "" {
		entry.PodIP = snap.PodIP
	}
	if snap.Locality.Rack == "" {
		snap.Locality.Rack = nodeName
	}
	if snap.AvailableImages == nil {
		snap.AvailableImages = make(map[string]models.ContainerImage)
	}
	if snap.Health != models.HealthHealthy && snap.Health != models.HealthDegraded && snap.Health != models.HealthUnhealthy {
		snap.Health = models.HealthUnhealthy
	}

	entry.Locality = snap.Locality
	entry.Health = snap.Health
	entry.CPUPercent = snap.CPUPercent
	entry.MemoryPercent = snap.MemoryPercent
	entry.ActiveTransfers = snap.ActiveTransfers
	entry.InterAgentHTTPRTTMs = rttMs
	entry.AvailableImages = cloneImages(snap.AvailableImages)
	entry.LastScraped = time.Now().UTC()
	entry.ConsecutiveFailures = 0
	entry.LastError = ""
	if !entry.PodReadyKnown {
		entry.Ready = true
		entry.PodReadyKnown = true
	}
	entry.NodeReady = snap.ReadyCondition

	slog.Info("telemetry updated",
		"peer", nodeName,
		"inter_agent_http_rtt_ms", rttMs,
		"cpu_pct", snap.CPUPercent,
		"mem_pct", snap.MemoryPercent,
		"cpu_percent", snap.CPUPercent,
		"memory_percent", snap.MemoryPercent,
		"health", snap.Health,
		"ready", entry.Ready,
		"node_ready", snap.ReadyCondition,
		"active_transfers", snap.ActiveTransfers,
	)
}

// RecordTelemetryFailure records a failed telemetry poll. A peer is excluded
// by the existing scoring engine after three consecutive failures.
func (pt *PeerTable) RecordTelemetryFailure(nodeName string, err error) {
	if nodeName == "" {
		return
	}
	if err == nil {
		err = errUnknownPeerFailure
	}

	pt.mu.Lock()
	entry, exists := pt.peers[nodeName]
	if !exists {
		entry = &PeerEntry{
			NodeName:        nodeName,
			Port:            8080,
			Health:          models.HealthHealthy,
			AvailableImages: make(map[string]models.ContainerImage),
		}
		pt.peers[nodeName] = entry
	}
	entry.ConsecutiveFailures++
	entry.LastError = err.Error()

	action := "retaining current health while waiting for retry"
	if entry.ConsecutiveFailures >= maxConsecutivePeerFailures {
		entry.Health = models.HealthUnhealthy
		entry.Ready = false
		entry.NodeReady = false
		action = "marked UNHEALTHY for scoring exclusion"
	}
	failureCount := entry.ConsecutiveFailures
	pt.mu.Unlock()

	slog.Warn("peer failure",
		"peer", nodeName,
		"error", err.Error(),
		"consecutive_failures", failureCount,
		"action", action,
	)
}

// PruneDiscovered removes peers that are no longer returned by Kubernetes.
// This prevents a deleted or rescheduled pod from remaining selectable
// forever when no HTTP failure is observed.
func (pt *PeerTable) PruneDiscovered(discovered []k8s.DiscoveredPeer) {
	active := make(map[string]struct{}, len(discovered))
	for _, peer := range discovered {
		active[peer.NodeName] = struct{}{}
	}

	pt.mu.Lock()
	defer pt.mu.Unlock()
	for nodeName := range pt.peers {
		if _, ok := active[nodeName]; !ok {
			delete(pt.peers, nodeName)
		}
	}
}

// GetAllPeers returns a stable snapshot copy of all known peers.
func (pt *PeerTable) GetAllPeers() []PeerEntry {
	pt.mu.RLock()
	defer pt.mu.RUnlock()

	result := make([]PeerEntry, 0, len(pt.peers))
	for _, peer := range pt.peers {
		entryCopy := *peer
		entryCopy.AvailableImages = cloneImages(peer.AvailableImages)
		entryCopy.ContentImages = cloneContentImages(peer.ContentImages)
		result = append(result, entryCopy)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].NodeName < result[j].NodeName })
	return result
}

// ToPeerSnapshots converts the current table into immutable models.PeerSnapshot
// values consumed directly by the existing scoring engine. permissiveImage is
// an explicit integration choice for early Kubernetes experiments where
// kubelet image inventory may lag; strict availability is available to callers.
//
// This is the kubelet-inventory view: it includes every known peer and lets the
// engine's own image gate decide. Selection based on verified Wayfinder content
// uses SelectPeerForImage with SourceContent instead.
func (pt *PeerTable) ToPeerSnapshots(permissiveImageAvailability bool, requestedImage string) []models.PeerSnapshot {
	pt.mu.RLock()
	defer pt.mu.RUnlock()

	snapshots := make([]models.PeerSnapshot, 0, len(pt.peers))
	for _, peer := range pt.peers {
		images := cloneImages(peer.AvailableImages)
		if permissiveImageAvailability && requestedImage != "" {
			if _, has := images[requestedImage]; !has {
				images[requestedImage] = models.ContainerImage{Name: requestedImage}
			}
		}

		// A peer that has not answered recently, or whose Pod is not ready,
		// is not safe to select even though discovery has found it.
		snapshots = append(snapshots, buildSnapshot(peer, images, pt.effectiveHealthLocked(peer)))
	}
	sort.Slice(snapshots, func(i, j int) bool { return snapshots[i].ID < snapshots[j].ID })
	return snapshots
}

// RecordContentImages replaces a peer's advertised Wayfinder content images.
// Only complete images are ever advertised by a conforming agent, and the
// table records exactly what was advertised, so a peer that has not imported an
// image ends up with an empty set rather than a guessed one.
//
// The endpoint is recorded alongside the images because a claim is only useful
// if a later stage can act on it. It is only filled in when the table does not
// already have it, so an image poll never overwrites the identity that
// telemetry discovery established.
//
// The previous set is replaced wholesale on every poll. That is deliberate: a
// partial overlay would let an image linger as "available" after the peer had
// stopped serving it, which is precisely the stale-claim failure that makes
// peer selection pick a node that cannot answer.
func (pt *PeerTable) RecordContentImages(nodeName, podIP string, port int, images map[string]ContentImage) {
	if nodeName == "" {
		return
	}
	now := time.Now().UTC()

	pt.mu.Lock()
	defer pt.mu.Unlock()

	entry, exists := pt.peers[nodeName]
	if !exists {
		entry = &PeerEntry{
			NodeName:        nodeName,
			Port:            port,
			Health:          models.HealthHealthy,
			AvailableImages: make(map[string]models.ContainerImage),
		}
		pt.peers[nodeName] = entry
	}
	if entry.PodIP == "" {
		entry.PodIP = podIP
	}
	if entry.Port == 0 {
		entry.Port = port
	}
	entry.ContentImages = cloneContentImages(images)
	entry.ContentImagesKnown = true
	entry.ContentImagesSynced = now
}

// ClearContentImages marks a peer's advertisement as unknown again, which is
// what happens when its /images endpoint stops answering. An unknown peer must
// not keep being treated as holding the images it last advertised.
func (pt *PeerTable) ClearContentImages(nodeName string) {
	if nodeName == "" {
		return
	}
	pt.mu.Lock()
	defer pt.mu.Unlock()
	entry, exists := pt.peers[nodeName]
	if !exists {
		return
	}
	entry.ContentImages = map[string]ContentImage{}
	entry.ContentImagesKnown = false
	entry.ContentImagesSynced = time.Time{}
}

// PeersWithContentImage returns the peers whose last successful /images poll
// advertised the given image, along with the digest they advertised.
//
// This is the candidate set Checkpoint 2C will hand to the existing scoring
// engine. It deliberately performs no scoring and applies no eligibility rules
// of its own: it answers only "who says they have this image", so that the
// scoring engine remains the single place where peers are ranked and filtered.
func (pt *PeerTable) PeersWithContentImage(reference string) []PeerImageClaim {
	key := strings.TrimSpace(reference)
	if key == "" {
		return nil
	}
	pt.mu.RLock()
	defer pt.mu.RUnlock()

	claims := make([]PeerImageClaim, 0, len(pt.peers))
	for _, peer := range pt.peers {
		if !peer.ContentImagesKnown {
			continue
		}
		image, ok := peer.ContentImages[key]
		if !ok {
			continue
		}
		claims = append(claims, PeerImageClaim{
			NodeName:     peer.NodeName,
			PodIP:        peer.PodIP,
			Port:         peer.Port,
			Reference:    image.Reference,
			Digest:       image.Digest,
			Health:       peer.Health,
			Ready:        peer.Ready,
			LastSyncedAt: peer.ContentImagesSynced,
		})
	}
	sort.Slice(claims, func(i, j int) bool { return claims[i].NodeName < claims[j].NodeName })
	return claims
}

// PeerImageClaim is one peer's assertion that it holds an image.
type PeerImageClaim struct {
	NodeName  string `json:"node"`
	PodIP     string `json:"pod_ip"`
	Port      int    `json:"port"`
	Reference string `json:"reference"`
	Digest    string `json:"digest"`
	// Health and Ready are copied through so a future selection stage can reason
	// about eligibility without a second lookup. They are the same values the
	// scoring engine already consumes via ToPeerSnapshots.
	Health       models.HealthStatus `json:"health"`
	Ready        bool                `json:"ready"`
	LastSyncedAt time.Time           `json:"last_synced_at"`
}

// HasContentImage reports whether a peer advertised the image. A peer whose
// advertisement has never been fetched reports false, because silence is not
// evidence of availability.
func (pt *PeerTable) HasContentImage(nodeName, reference string) bool {
	pt.mu.RLock()
	defer pt.mu.RUnlock()
	entry, exists := pt.peers[nodeName]
	if !exists || !entry.ContentImagesKnown {
		return false
	}
	_, ok := entry.ContentImages[strings.TrimSpace(reference)]
	return ok
}

// ContentImagesFor returns a peer's advertised images.
func (pt *PeerTable) ContentImagesFor(nodeName string) map[string]ContentImage {
	pt.mu.RLock()
	defer pt.mu.RUnlock()
	entry, exists := pt.peers[nodeName]
	if !exists || !entry.ContentImagesKnown {
		return map[string]ContentImage{}
	}
	return cloneContentImages(entry.ContentImages)
}

func cloneContentImages(images map[string]ContentImage) map[string]ContentImage {
	cloned := make(map[string]ContentImage, len(images))
	for key, image := range images {
		clone := image
		if image.LayerDigests != nil {
			clone.LayerDigests = append([]string(nil), image.LayerDigests...)
		}
		cloned[key] = clone
	}
	return cloned
}

func cloneImages(images map[string]models.ContainerImage) map[string]models.ContainerImage {
	cloned := make(map[string]models.ContainerImage, len(images))
	for key, image := range images {
		cloned[key] = image
	}
	return cloned
}
