package simulation

import (
	"fmt"
	"sync"

	"wayfinder/internal/models"
)

// Cluster manages the active nodes and image peers in the simulated environment.
type Cluster struct {
	mu    sync.RWMutex
	peers map[string]*models.Peer
}

// NewCluster initializes an empty cluster.
func NewCluster() *Cluster {
	return &Cluster{
		peers: make(map[string]*models.Peer),
	}
}

// RegisterPeer adds a peer node to the cluster.
func (c *Cluster) RegisterPeer(peer *models.Peer) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.peers[peer.ID] = peer
}

// GetPeer retrieves a pointer to a specific peer.
func (c *Cluster) GetPeer(id string) (*models.Peer, error) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	p, exists := c.peers[id]
	if !exists {
		return nil, fmt.Errorf("peer %q not found in cluster", id)
	}
	return p, nil
}

// GetAllSnapshots returns point-in-time immutable snapshots of all registered peers.
func (c *Cluster) GetAllSnapshots() []models.PeerSnapshot {
	c.mu.RLock()
	defer c.mu.RUnlock()

	snapshots := make([]models.PeerSnapshot, 0, len(c.peers))
	for _, p := range c.peers {
		snapshots = append(snapshots, p.CloneSnapshot())
	}
	return snapshots
}

// UpdateTelemetry updates a peer's dynamic telemetry.
func (c *Cluster) UpdateTelemetry(peerID string, telemetry models.Telemetry) error {
	p, err := c.GetPeer(peerID)
	if err != nil {
		return err
	}
	p.SetTelemetry(telemetry)
	return nil
}

// UpdateHealth updates a peer's health status.
func (c *Cluster) UpdateHealth(peerID string, health models.HealthStatus) error {
	p, err := c.GetPeer(peerID)
	if err != nil {
		return err
	}
	p.SetHealth(health)
	return nil
}

// AddImageToPeer assigns an image to a peer node's local cache.
func (c *Cluster) AddImageToPeer(peerID string, img models.ContainerImage) error {
	p, err := c.GetPeer(peerID)
	if err != nil {
		return err
	}
	p.AddImage(img)
	return nil
}
