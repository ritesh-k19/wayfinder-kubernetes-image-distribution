package tests

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"wayfinder/internal/agent"
	"wayfinder/internal/config"
	"wayfinder/internal/k8s"
	"wayfinder/internal/models"
	"wayfinder/internal/scoring"
)

func TestAgentHealthzEndpoint(t *testing.T) {
	cfg := config.DefaultConfig()
	engine := scoring.NewEngine(cfg.Scoring)
	table := agent.NewPeerTable()
	collector := k8s.NewNodeCollector(nil, "test-node", "10.244.1.5")
	server := agent.NewServer(collector, table, engine, "test-node", 0)

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	w := httptest.NewRecorder()
	server.Handler().ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200, got %d", w.Code)
	}

	var resp map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("failed to decode json: %v", err)
	}
	if resp["status"] != "ok" || resp["node"] != "test-node" {
		t.Errorf("unexpected response: %+v", resp)
	}
}

func TestAgentTelemetryEndpoint(t *testing.T) {
	collector := k8s.NewNodeCollector(nil, "worker-node-1", "10.244.1.10")
	snap, err := collector.Collect(context.Background(), 0)
	if err != nil {
		t.Fatalf("Collect failed: %v", err)
	}

	if snap.NodeName != "worker-node-1" {
		t.Errorf("expected node worker-node-1, got %q", snap.NodeName)
	}
	if snap.Health != models.HealthHealthy {
		t.Errorf("expected healthy status in mock mode, got %v", snap.Health)
	}
}

func TestAgentPeersAndSelectPeer(t *testing.T) {
	cfg := config.DefaultConfig()
	engine := scoring.NewEngine(cfg.Scoring)
	table := agent.NewPeerTable()
	collector := k8s.NewNodeCollector(nil, "worker-1", "10.244.1.1")
	server := agent.NewServer(collector, table, engine, "worker-1", 0)

	// worker-2: lower RTT (5ms), lower CPU (15%)
	table.RecordTelemetrySuccess("worker-2", k8s.NodeTelemetrySnapshot{
		NodeName:       "worker-2",
		PodIP:          "10.244.2.2",
		Locality:       models.Locality{Region: "default-region", Zone: "default-zone", Rack: "worker-2"},
		Health:         models.HealthHealthy,
		ReadyCondition: true,
		CPUPercent:     15.0,
		MemoryPercent:  20.0,
		AvailableImages: map[string]models.ContainerImage{
			"ubuntu:24.04": {Name: "ubuntu", Tag: "24.04"},
		},
	}, 5.0)

	// worker-3: higher RTT (45ms), higher CPU (60%)
	table.RecordTelemetrySuccess("worker-3", k8s.NodeTelemetrySnapshot{
		NodeName:       "worker-3",
		PodIP:          "10.244.3.3",
		Locality:       models.Locality{Region: "default-region", Zone: "default-zone", Rack: "worker-3"},
		Health:         models.HealthHealthy,
		ReadyCondition: true,
		CPUPercent:     60.0,
		MemoryPercent:  70.0,
		AvailableImages: map[string]models.ContainerImage{
			"ubuntu:24.04": {Name: "ubuntu", Tag: "24.04"},
		},
	}, 45.0)

	peers := table.GetAllPeers()
	if len(peers) != 2 {
		t.Fatalf("expected 2 peers, got %d", len(peers))
	}

	reqBody, _ := json.Marshal(agent.SelectPeerRequest{Image: "ubuntu:24.04"})
	httpReq := httptest.NewRequest(http.MethodPost, "/select-peer", bytes.NewReader(reqBody))
	w := httptest.NewRecorder()
	server.Handler().ServeHTTP(w, httpReq)

	if w.Code != http.StatusOK {
		t.Fatalf("expected HTTP 200, got %d: %s", w.Code, w.Body.String())
	}

	var selResp agent.SelectPeerResponse
	if err := json.Unmarshal(w.Body.Bytes(), &selResp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}

	// worker-2 should win due to lower inter-agent HTTP RTT and lower load.
	if selResp.SelectedPeer != "worker-2" {
		t.Errorf("expected worker-2 to be selected, got %q", selResp.SelectedPeer)
	}
	if selResp.IsRegistryFallback {
		t.Errorf("did not expect registry fallback")
	}
}

func TestAgentReadinessAndStrictImageDefault(t *testing.T) {
	cfg := config.DefaultConfig()
	engine := scoring.NewEngine(cfg.Scoring)
	table := agent.NewPeerTable()
	collector := k8s.NewNodeCollector(nil, "worker-1", "10.0.0.1")
	server := agent.NewServer(collector, table, engine, "worker-1", 0)

	readyReq := httptest.NewRequest(http.MethodGet, "/readyz", nil)
	readyResp := httptest.NewRecorder()
	server.Handler().ServeHTTP(readyResp, readyReq)
	if readyResp.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected unready agent to return 503, got %d", readyResp.Code)
	}
	server.SetReady(true)
	readyReq = httptest.NewRequest(http.MethodGet, "/readyz", nil)
	readyResp = httptest.NewRecorder()
	server.Handler().ServeHTTP(readyResp, readyReq)
	if readyResp.Code != http.StatusOK {
		t.Fatalf("expected ready agent to return 200, got %d", readyResp.Code)
	}

	table.RecordTelemetrySuccess("worker-2", k8s.NodeTelemetrySnapshot{
		NodeName:       "worker-2",
		Health:         models.HealthHealthy,
		ReadyCondition: true,
		CPUPercent:     10,
		MemoryPercent:  10,
	}, 5)

	strictReq := httptest.NewRequest(http.MethodPost, "/select-peer", bytes.NewBufferString(`{"image":"ubuntu:24.04"}`))
	strictResp := httptest.NewRecorder()
	server.Handler().ServeHTTP(strictResp, strictReq)
	var strict agent.SelectPeerResponse
	if err := json.Unmarshal(strictResp.Body.Bytes(), &strict); err != nil {
		t.Fatalf("failed to decode strict response: %v", err)
	}
	if !strict.IsRegistryFallback {
		t.Fatal("expected strict image availability gate to fall back")
	}

	permissiveReq := httptest.NewRequest(http.MethodPost, "/select-peer", bytes.NewBufferString(`{"image":"ubuntu:24.04","permissive":true}`))
	permissiveResp := httptest.NewRecorder()
	server.Handler().ServeHTTP(permissiveResp, permissiveReq)
	var permissive agent.SelectPeerResponse
	if err := json.Unmarshal(permissiveResp.Body.Bytes(), &permissive); err != nil {
		t.Fatalf("failed to decode permissive response: %v", err)
	}
	if permissive.IsRegistryFallback || permissive.SelectedPeer != "worker-2" {
		t.Fatalf("expected explicit permissive selection, got %+v", permissive)
	}
}

func TestPeerTelemetryExpires(t *testing.T) {
	table := agent.NewPeerTable()
	table.RecordTelemetrySuccess("worker-1", k8s.NodeTelemetrySnapshot{
		NodeName:       "worker-1",
		Health:         models.HealthHealthy,
		ReadyCondition: true,
	}, 5)
	table.SetMaxTelemetryAge(time.Nanosecond)
	time.Sleep(time.Millisecond)
	snapshots := table.ToPeerSnapshots(false, "ubuntu:24.04")
	if len(snapshots) != 1 || snapshots[0].Health != models.HealthUnhealthy {
		t.Fatalf("expected stale peer to be excluded, got %+v", snapshots)
	}
}

func TestPeerReplacementResetsTelemetry(t *testing.T) {
	table := agent.NewPeerTable()
	table.RegisterDiscovered(k8s.DiscoveredPeer{
		NodeName: "worker-1", PodName: "agent-a", PodUID: "uid-a", PodIP: "10.0.0.1", Port: 8080, Ready: true,
	})
	table.RecordTelemetrySuccess("worker-1", k8s.NodeTelemetrySnapshot{
		NodeName:       "worker-1",
		Health:         models.HealthHealthy,
		ReadyCondition: true,
		AvailableImages: map[string]models.ContainerImage{
			"ubuntu:24.04": {Name: "ubuntu", Tag: "24.04"},
		},
	}, 5)

	table.RegisterDiscovered(k8s.DiscoveredPeer{
		NodeName: "worker-1", PodName: "agent-b", PodUID: "uid-b", PodIP: "10.0.0.2", Port: 8080, Ready: true,
	})
	peers := table.GetAllPeers()
	if len(peers) != 1 {
		t.Fatalf("expected one replaced peer, got %d", len(peers))
	}
	if !peers[0].LastScraped.IsZero() || len(peers[0].AvailableImages) != 0 {
		t.Fatalf("expected replacement pod telemetry reset, got %+v", peers[0])
	}
}

func TestPeerFailureExclusionAndFallback(t *testing.T) {
	cfg := config.DefaultConfig()
	engine := scoring.NewEngine(cfg.Scoring)
	table := agent.NewPeerTable()

	table.RegisterDiscovered(k8s.DiscoveredPeer{NodeName: "peer-x", PodIP: "10.0.0.1", Port: 8080})
	table.RecordTelemetrySuccess("peer-x", k8s.NodeTelemetrySnapshot{
		NodeName:       "peer-x",
		PodIP:          "10.0.0.1",
		Health:         models.HealthHealthy,
		ReadyCondition: true,
		AvailableImages: map[string]models.ContainerImage{
			"ubuntu:24.04": {Name: "ubuntu", Tag: "24.04"},
		},
	}, 10.0)

	// Inject three consecutive failures.
	errSample := http.ErrHandlerTimeout
	table.RecordTelemetryFailure("peer-x", errSample)
	table.RecordTelemetryFailure("peer-x", errSample)
	table.RecordTelemetryFailure("peer-x", errSample)

	peers := table.GetAllPeers()
	if len(peers) != 1 {
		t.Fatalf("expected 1 peer in table, got %d", len(peers))
	}
	if peers[0].Health != models.HealthUnhealthy {
		t.Errorf("expected peer-x to be marked UNHEALTHY after 3 failures, got %v", peers[0].Health)
	}

	snapshots := table.ToPeerSnapshots(true, "ubuntu:24.04")
	localLoc := models.Locality{Region: "default-region", Zone: "default-zone", Rack: "local"}
	decision := engine.SelectBestPeer(snapshots, "ubuntu:24.04", localLoc)

	if !decision.IsRegistryFallback {
		t.Errorf("expected registry fallback when all peers are unhealthy, got selected peer %q", decision.SelectedPeerID)
	}
}

func TestInterAgentHTTPRTTMeasurement(t *testing.T) {
	mockPeer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(10 * time.Millisecond) // simulated network latency
		snap := k8s.NodeTelemetrySnapshot{
			NodeName:       "remote-peer",
			PodIP:          "127.0.0.1",
			Health:         models.HealthHealthy,
			ReadyCondition: true,
			CPUPercent:     25.0,
			MemoryPercent:  30.0,
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(snap)
	}))
	defer mockPeer.Close()

	address := mockPeer.Listener.Addr().(*net.TCPAddr)
	table := agent.NewPeerTable()
	syncer := agent.NewSyncer(nil, table, time.Second)
	peer := k8s.DiscoveredPeer{
		NodeName: "remote-peer",
		PodIP:    address.IP.String(),
		Port:     address.Port,
	}

	if err := syncer.PollPeer(context.Background(), peer); err != nil {
		t.Fatalf("PollPeer failed: %v", err)
	}

	peers := table.GetAllPeers()
	if len(peers) != 1 {
		t.Fatalf("expected 1 peer, got %d", len(peers))
	}
	if peers[0].InterAgentHTTPRTTMs <= 0 {
		t.Errorf("expected positive inter-agent HTTP RTT, got %f", peers[0].InterAgentHTTPRTTMs)
	}
}
