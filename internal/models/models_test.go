package models

import (
	"testing"
)

func TestLocalityDistance(t *testing.T) {
	clientLoc := Locality{Region: "us-east", Zone: "us-east-1a", Rack: "rack-1"}

	sameRack := Locality{Region: "us-east", Zone: "us-east-1a", Rack: "rack-1"}
	sameZoneDiffRack := Locality{Region: "us-east", Zone: "us-east-1a", Rack: "rack-2"}
	diffZoneSameRegion := Locality{Region: "us-east", Zone: "us-east-1b", Rack: "rack-1"}
	diffRegion := Locality{Region: "us-west", Zone: "us-west-1a", Rack: "rack-1"}

	if d := sameRack.LocalityDistance(clientLoc); d != 0.0 {
		t.Errorf("expected 0.0 distance for same rack, got %f", d)
	}
	if d := sameZoneDiffRack.LocalityDistance(clientLoc); d != 0.2 {
		t.Errorf("expected 0.2 distance for same zone diff rack, got %f", d)
	}
	if d := diffZoneSameRegion.LocalityDistance(clientLoc); d != 0.6 {
		t.Errorf("expected 0.6 distance for diff zone, got %f", d)
	}
	if d := diffRegion.LocalityDistance(clientLoc); d != 1.0 {
		t.Errorf("expected 1.0 distance for diff region, got %f", d)
	}
}

func TestPeerImageInventory(t *testing.T) {
	loc := Locality{Region: "us-east", Zone: "zone-a", Rack: "rack-1"}
	telem := NewTelemetry(10.0, 1000.0, 10.0, 10.0, 0.0, 0)
	peer := NewPeer("node-1", loc, HealthHealthy, telem)

	img1 := ContainerImage{Name: "nginx", Tag: "1.25", Digest: "sha256:111", SizeBytes: 15 * 1024 * 1024}
	img2 := ContainerImage{Name: "redis", Tag: "7.2", Digest: "sha256:222", SizeBytes: 25 * 1024 * 1024}

	peer.AddImage(img1)
	peer.AddImage(img2)

	if !peer.HasImage("nginx:1.25") {
		t.Errorf("expected peer to have nginx:1.25")
	}
	if !peer.HasImage("nginx") {
		t.Errorf("expected peer to have nginx by short name")
	}
	if !peer.HasImage("redis:7.2") {
		t.Errorf("expected peer to have redis:7.2")
	}
	if peer.HasImage("golang:1.22") {
		t.Errorf("expected peer not to have golang:1.22")
	}

	peer.RemoveImage("nginx")
	if peer.HasImage("nginx:1.25") {
		t.Errorf("expected nginx to be removed")
	}
}

func TestTelemetryValidationClamping(t *testing.T) {
	telem := NewTelemetry(-10.0, -50.0, 150.0, -20.0, 110.0, -5)

	if telem.LatencyMs != 0.0 {
		t.Errorf("expected negative latency to clamp to 0.0, got %f", telem.LatencyMs)
	}
	if telem.BandwidthMbps != 0.0 {
		t.Errorf("expected negative bandwidth to clamp to 0.0, got %f", telem.BandwidthMbps)
	}
	if telem.CPUPercent != 100.0 {
		t.Errorf("expected >100 CPU to clamp to 100.0, got %f", telem.CPUPercent)
	}
	if telem.MemoryPercent != 0.0 {
		t.Errorf("expected negative mem to clamp to 0.0, got %f", telem.MemoryPercent)
	}
	if telem.PacketLossPercent != 100.0 {
		t.Errorf("expected >100 packet loss to clamp to 100.0, got %f", telem.PacketLossPercent)
	}
	if telem.ActiveTransfers != 0 {
		t.Errorf("expected negative active transfers to clamp to 0, got %d", telem.ActiveTransfers)
	}
}
