package models

import (
	"fmt"
	"sync"
)

// HealthStatus represents the operational state of a peer node.
type HealthStatus string

const (
	HealthHealthy   HealthStatus = "HEALTHY"
	HealthDegraded  HealthStatus = "DEGRADED"
	HealthUnhealthy HealthStatus = "UNHEALTHY"
)

// Locality represents the topological location of a peer in the cluster.
type Locality struct {
	Region string `json:"region"`
	Zone   string `json:"zone"`
	Rack   string `json:"rack"`
}

// LocalityDistance evaluates topological distance from a target locality.
// Returns a normalized distance ordinal:
// 0.0 -> Same Rack / Same Host
// 0.2 -> Same Zone, different Rack
// 0.6 -> Same Region, different Zone
// 1.0 -> Cross Region / External
func (l Locality) LocalityDistance(target Locality) float64 {
	if l.Region != target.Region {
		return 1.0
	}
	if l.Zone != target.Zone {
		return 0.6
	}
	if l.Rack != target.Rack {
		return 0.2
	}
	return 0.0
}

// Peer represents an individual node in the Kubernetes cluster acting as an image peer.
type Peer struct {
	mu              sync.RWMutex
	ID              string                    `json:"id"`
	Locality        Locality                  `json:"locality"`
	Health          HealthStatus              `json:"health"`
	Telemetry       Telemetry                 `json:"telemetry"`
	AvailableImages map[string]ContainerImage `json:"available_images"`
}

// NewPeer constructs a new Peer instance with thread-safe initialization.
func NewPeer(id string, locality Locality, health HealthStatus, telemetry Telemetry) *Peer {
	return &Peer{
		ID:              id,
		Locality:        locality,
		Health:          health,
		Telemetry:       telemetry,
		AvailableImages: make(map[string]ContainerImage),
	}
}

// HasImage checks if the peer possesses a specific container image (by full name or simple name).
func (p *Peer) HasImage(imageName string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()

	if _, exists := p.AvailableImages[imageName]; exists {
		return true
	}
	// Also check without tag or by tag match
	for _, img := range p.AvailableImages {
		if img.Name == imageName || img.FullName() == imageName {
			return true
		}
	}
	return false
}

// AddImage registers an available image on this peer.
func (p *Peer) AddImage(img ContainerImage) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.AvailableImages[img.FullName()] = img
}

// RemoveImage removes an image from this peer's inventory.
func (p *Peer) RemoveImage(imageName string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.AvailableImages, imageName)
	for key, img := range p.AvailableImages {
		if img.Name == imageName || img.FullName() == imageName {
			delete(p.AvailableImages, key)
		}
	}
}

// GetTelemetry returns a copy of current telemetry snapshot.
func (p *Peer) GetTelemetry() Telemetry {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.Telemetry
}

// SetTelemetry updates the telemetry snapshot thread-safely.
func (p *Peer) SetTelemetry(t Telemetry) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.Telemetry = t
}

// SetHealth updates the peer health status.
func (p *Peer) SetHealth(h HealthStatus) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.Health = h
}

// IncrementActiveTransfers safely increments the active transfers count.
func (p *Peer) IncrementActiveTransfers() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.Telemetry.ActiveTransfers++
}

// DecrementActiveTransfers safely decrements the active transfers count.
func (p *Peer) DecrementActiveTransfers() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.Telemetry.ActiveTransfers > 0 {
		p.Telemetry.ActiveTransfers--
	}
}

// CloneSnapshot creates a non-pointer shallow copy suitable for calculation without holding locks.
func (p *Peer) CloneSnapshot() PeerSnapshot {
	p.mu.RLock()
	defer p.mu.RUnlock()

	imgs := make(map[string]ContainerImage, len(p.AvailableImages))
	for k, v := range p.AvailableImages {
		imgs[k] = v
	}

	return PeerSnapshot{
		ID:              p.ID,
		Locality:        p.Locality,
		Health:          p.Health,
		Telemetry:       p.Telemetry,
		AvailableImages: imgs,
	}
}

// PeerSnapshot is an immutable view of a peer at a specific instant.
type PeerSnapshot struct {
	ID              string
	Locality        Locality
	Health          HealthStatus
	Telemetry       Telemetry
	AvailableImages map[string]ContainerImage
}

func (s PeerSnapshot) HasImage(imageName string) bool {
	if _, exists := s.AvailableImages[imageName]; exists {
		return true
	}
	for _, img := range s.AvailableImages {
		if img.Name == imageName || img.FullName() == imageName {
			return true
		}
	}
	return false
}

func (s PeerSnapshot) String() string {
	return fmt.Sprintf("[%s] health=%s zone=%s lat=%.1fms cpu=%.1f%% mem=%.1f%% loss=%.1f%% trans=%d",
		s.ID, s.Health, s.Locality.Zone, s.Telemetry.LatencyMs, s.Telemetry.CPUPercent,
		s.Telemetry.MemoryPercent, s.Telemetry.PacketLossPercent, s.Telemetry.ActiveTransfers)
}
