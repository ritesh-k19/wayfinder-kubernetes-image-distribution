package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"wayfinder/internal/config"
	"wayfinder/internal/k8s"
	"wayfinder/internal/models"
	"wayfinder/internal/observability"
	"wayfinder/internal/oci/images"
	"wayfinder/internal/oci/importer"
	"wayfinder/internal/scoring"
)

// SelectPeerRequest models the JSON payload for triggering a peer-selection
// decision. The default is strict image matching; permissive mode is an
// explicit experiment for clusters whose kubelet image inventory is lagging.
type SelectPeerRequest struct {
	Image          string           `json:"image"`
	Permissive     *bool            `json:"permissive,omitempty"`
	ClientLocality *models.Locality `json:"client_locality,omitempty"`
	// Source selects which evidence of image availability is used:
	//   "content" - only peers that advertised the image as verified Wayfinder
	//               content (the default whenever the agent has a content store)
	//   "kubelet" - the kubelet's Node.Status.Images inventory (pre-existing
	//               behaviour)
	// "content" is always strict, so it cannot be combined with permissive.
	Source string `json:"source,omitempty"`
}

// SelectPeerResponse returns the peer-selection decision and score breakdown.
type SelectPeerResponse struct {
	Image              string                  `json:"image"`
	ClientNode         string                  `json:"client_node"`
	ClientLocality     models.Locality         `json:"client_locality"`
	SelectedPeer       string                  `json:"selected_peer,omitempty"`
	IsRegistryFallback bool                    `json:"is_registry_fallback"`
	FallbackReason     string                  `json:"fallback_reason,omitempty"`
	SelectedScore      float64                 `json:"selected_score,omitempty"`
	Reason             string                  `json:"reason"`
	CandidateScores    []models.ScoreBreakdown `json:"candidate_scores"`
	Notice             string                  `json:"notice"`

	// Source records which availability evidence produced this decision.
	Source ImageSelectionSource `json:"source"`
	// ImageHolderCount is how many peers advertised the image at all, before the
	// engine's health gate. It separates "nobody has this image" from "the image
	// exists but no holder was eligible".
	ImageHolderCount int `json:"image_holder_count"`
	// SelectedPeerIP, SelectedPeerPort and SelectedImageDigest are the winner's
	// endpoint and the manifest digest it advertised. Checkpoint 2D fetches this
	// exact digest rather than trusting the tag.
	SelectedPeerIP      string `json:"selected_peer_ip,omitempty"`
	SelectedPeerPort    int    `json:"selected_peer_port,omitempty"`
	SelectedImageDigest string `json:"selected_image_digest,omitempty"`
	// CandidateDigests maps each candidate peer to the digest it advertised.
	CandidateDigests map[string]string `json:"candidate_digests,omitempty"`
}

// Server exposes the Wayfinder agent HTTP API. It is intentionally small and
// unauthenticated for this local prototype; the Service is namespace-scoped.
type Server struct {
	collector      *k8s.NodeCollector
	peerTable      *PeerTable
	scoringEngine  *scoring.Engine
	metrics        *observability.WayfinderMetrics
	nodeName       string
	localLocality  models.Locality
	activeRequests int64
	ready          atomic.Bool
	handler        http.Handler
	httpServer     *http.Server
	listener       net.Listener

	// Wayfinder content store integration. These are nil unless the agent was
	// given a content root, which is what keeps /images meaningful: an agent
	// with no store reports complete=false rather than advertising kubelet
	// inventory as if it were verified local content.
	imageMu       sync.RWMutex
	imageCatalog  *images.Catalog
	imageImporter *importer.Importer
	imageSource   importer.Source
	imagePuller   *ImagePuller
	// ociHandler is the existing read-only OCI distribution handler, mounted so
	// that this agent can serve the content it has imported to its peers and to
	// containerd. It is the same handler the wayfinder-registry binary uses, not
	// a second implementation.
	ociHandler http.Handler

	serverMu sync.Mutex
	started  bool
}

// NewServer initializes the agent HTTP server.
func NewServer(collector *k8s.NodeCollector, peerTable *PeerTable, scoringEngine *scoring.Engine, nodeName string, port int) *Server {
	if port <= 0 {
		port = 8080
	}
	if peerTable == nil {
		peerTable = NewPeerTable()
	}
	if scoringEngine == nil {
		defaults := config.DefaultConfig()
		scoringEngine = scoring.NewEngine(defaults.Scoring)
	}

	s := &Server{
		collector:     collector,
		peerTable:     peerTable,
		scoringEngine: scoringEngine,
		metrics:       observability.MustNewWayfinderMetrics(),
		nodeName:      nodeName,
		localLocality: models.Locality{
			Region: "default-region",
			Zone:   "default-zone",
			Rack:   nodeName,
		},
	}
	s.metrics.SetAgentReady(nodeName, false)

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", s.handleHealthz)
	mux.HandleFunc("/readyz", s.handleReadyz)
	mux.HandleFunc("/telemetry", s.handleTelemetry)
	mux.HandleFunc("/peers", s.handlePeers)
	mux.HandleFunc("/select-peer", s.handleSelectPeer)
	// GET advertises the images this node holds as verified local content; POST
	// imports one from an upstream registry into that content store.
	mux.HandleFunc("/images", s.handleImages)
	// Pulls an image from the peers Checkpoint 2C selected, verifying every blob
	// and falling back to the next scored peer on failure.
	mux.HandleFunc("/pull-image", s.handlePullImage)
	// The OCI distribution endpoints, so this agent can serve the content it
	// holds to its peers and to containerd.
	s.mountOCIHandler(mux)
	// Prometheus scrape endpoint. It exposes only low-cardinality counters,
	// gauges, and histograms maintained by internal/observability.
	mux.Handle("/metrics", s.metrics.Handler())
	// Versioned aliases make the simple API easy to consume from a small
	// client while retaining the short paths used by kubectl examples.
	mux.HandleFunc("/api/v1/telemetry", s.handleTelemetry)
	mux.HandleFunc("/api/v1/peers", s.handlePeers)
	mux.HandleFunc("/api/v1/select-peer", s.handleSelectPeer)
	mux.HandleFunc("/api/v1/images", s.handleImages)
	mux.HandleFunc("/api/v1/pull-image", s.handlePullImage)
	mux.Handle("/api/v1/metrics", s.metrics.Handler())
	s.handler = mux

	s.httpServer = &http.Server{
		Addr:              fmt.Sprintf(":%d", port),
		Handler:           s.handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      5 * time.Second,
		IdleTimeout:       30 * time.Second,
	}
	return s
}

// Handler returns the HTTP handler, which is useful for unit tests and for
// embedding the API in another server.
func (s *Server) Handler() http.Handler {
	return s.handler
}

// Addr returns the bound address after Start, or the configured address before
// Start.
func (s *Server) Addr() string {
	s.serverMu.Lock()
	defer s.serverMu.Unlock()
	if s.listener != nil {
		return s.listener.Addr().String()
	}
	return s.httpServer.Addr
}

// SetLocalLocality updates the locality used as the client location by the
// existing scoring engine.
func (s *Server) SetLocalLocality(locality models.Locality) {
	s.serverMu.Lock()
	defer s.serverMu.Unlock()
	s.localLocality = locality
}

// SetReady updates the Kubernetes readiness state used by /readyz.
func (s *Server) SetReady(ready bool) {
	s.ready.Store(ready)
	s.metrics.SetAgentReady(s.nodeName, ready)
}

// Metrics exposes the agent's Prometheus registry so other components in the
// same process can record into the same scrape.
func (s *Server) Metrics() *observability.WayfinderMetrics {
	return s.metrics
}

// Ready reports whether startup Kubernetes access and node telemetry were
// successfully established.
func (s *Server) Ready() bool {
	return s.ready.Load()
}

func (s *Server) currentLocalLocality() models.Locality {
	s.serverMu.Lock()
	defer s.serverMu.Unlock()
	return s.localLocality
}

// Start binds the listener synchronously and then serves requests in the
// background. Synchronous binding makes address and permission errors visible
// to the caller instead of silently leaving an unready agent.
func (s *Server) Start() error {
	s.serverMu.Lock()
	if s.started {
		s.serverMu.Unlock()
		return nil
	}
	listener, err := net.Listen("tcp", s.httpServer.Addr)
	if err != nil {
		s.serverMu.Unlock()
		return fmt.Errorf("listen on %s: %w", s.httpServer.Addr, err)
	}
	s.listener = listener
	s.httpServer.Addr = listener.Addr().String()
	s.started = true
	s.serverMu.Unlock()

	slog.Info("starting Wayfinder agent HTTP server", "addr", listener.Addr().String(), "node", s.nodeName)
	go func() {
		if serveErr := s.httpServer.Serve(listener); serveErr != nil && serveErr != http.ErrServerClosed {
			slog.Error("agent HTTP server failed", "error", serveErr)
		}
	}()
	return nil
}

// Shutdown cleanly stops the HTTP server.
func (s *Server) Shutdown(ctx context.Context) error {
	s.serverMu.Lock()
	started := s.started
	s.serverMu.Unlock()
	if !started {
		return nil
	}
	return s.httpServer.Shutdown(ctx)
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		slog.Debug("failed to encode HTTP response", "error", err)
	}
}

// handleHealthz handles the liveness probe. Process health is kept
// independent from peer availability so one unhealthy peer does not restart
// every agent in the DaemonSet.
func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"status": "ok",
		"node":   s.nodeName,
	})
}

// handleReadyz reports whether the agent has established its Kubernetes
// client and successfully read its local Node. Liveness remains independent.
func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !s.Ready() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{
			"status": "not_ready",
			"node":   s.nodeName,
		})
		return
	}

	// Re-check the local Node on readiness probes so API/RBAC failures after
	// startup remove the agent from the Service without triggering liveness
	// restarts.
	if s.collector != nil {
		ctx, cancel := context.WithTimeout(r.Context(), 1*time.Second)
		snapshot, err := s.collector.Collect(ctx, 0)
		cancel()
		if err != nil || !snapshot.ReadyCondition || strings.Contains(snapshot.TelemetryNotes, "failed to get node") {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{
				"status": "not_ready",
				"node":   s.nodeName,
			})
			return
		}
		s.SetLocalLocality(snapshot.Locality)
	}

	writeJSON(w, http.StatusOK, map[string]string{
		"status": "ready",
		"node":   s.nodeName,
	})
}

// handleTelemetry serves this node's live Kubernetes and host telemetry.
func (s *Server) handleTelemetry(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if s.collector == nil {
		http.Error(w, "telemetry collector is not configured", http.StatusServiceUnavailable)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	active := int(atomic.LoadInt64(&s.activeRequests))
	snap, err := s.collector.Collect(ctx, active)
	if err != nil {
		s.metrics.RecordTelemetryCollectionFailure()
		http.Error(w, fmt.Sprintf("failed to collect telemetry: %v", err), http.StatusInternalServerError)
		return
	}
	// Keep selection locality current even if node labels change after startup,
	// but do not replace a good locality with defaults after an API failure.
	if !strings.Contains(snap.TelemetryNotes, "failed to get node") {
		s.SetLocalLocality(snap.Locality)
	}
	writeJSON(w, http.StatusOK, snap)
}

// handlePeers serves the in-memory peer table.
func (s *Server) handlePeers(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	peers := s.peerTable.GetAllPeers()
	s.metrics.SetPeersKnown(len(peers))
	for _, peer := range peers {
		// Publish the most recent measured RTT and health for every known peer
		// so the scrape reflects live telemetry, not only selection passes.
		if peer.InterAgentHTTPRTTMs > 0 {
			s.metrics.RecordPeerLatency(peer.NodeName, time.Duration(peer.InterAgentHTTPRTTMs*float64(time.Millisecond)))
		}
		if !peer.Ready || peer.Health == models.HealthUnhealthy {
			s.metrics.PeerEligible.Set(0, peer.NodeName)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"node":         s.nodeName,
		"peer_count":   len(peers),
		"peers":        peers,
		"generated_at": time.Now().UTC(),
	})
}

// handleSelectPeer invokes the existing Phase 1 scoring engine over the live
// in-memory snapshots. It does not intercept or transfer image layers.
func (s *Server) handleSelectPeer(w http.ResponseWriter, r *http.Request) {
	atomic.AddInt64(&s.activeRequests, 1)
	defer atomic.AddInt64(&s.activeRequests, -1)

	var req SelectPeerRequest
	switch r.Method {
	case http.MethodPost:
		r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
		decoder := json.NewDecoder(io.LimitReader(r.Body, 64<<10))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&req); err != nil {
			http.Error(w, fmt.Sprintf("invalid JSON request body: %v", err), http.StatusBadRequest)
			return
		}
		var extra any
		if err := decoder.Decode(&extra); err != io.EOF {
			if err == nil {
				err = fmt.Errorf("multiple JSON values")
			}
			http.Error(w, fmt.Sprintf("invalid JSON request body: %v", err), http.StatusBadRequest)
			return
		}
	case http.MethodGet:
		req.Image = r.URL.Query().Get("image")
		if raw := r.URL.Query().Get("permissive"); raw != "" {
			value, err := strconv.ParseBool(raw)
			if err != nil {
				http.Error(w, "permissive must be true or false", http.StatusBadRequest)
				return
			}
			req.Permissive = &value
		}
		req.Source = r.URL.Query().Get("source")
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	req.Image = strings.TrimSpace(req.Image)
	if req.Image == "" {
		http.Error(w, "missing required field: 'image'", http.StatusBadRequest)
		return
	}
	if len(req.Image) > 512 {
		http.Error(w, "image must be 512 characters or fewer", http.StatusBadRequest)
		return
	}

	// Decide which availability evidence to use.
	//
	// "content" is the default whenever this agent has a Wayfinder content store,
	// because only that store holds content whose digests Wayfinder has actually
	// verified. An agent without a store keeps the pre-existing kubelet behaviour
	// so nothing that relied on it changes.
	source, err := s.resolveSelectionSource(req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	// Strict mode preserves the existing image-availability gate. A caller
	// can opt into permissive mode while kubelet image inventory is warming.
	permissive := false
	if req.Permissive != nil {
		permissive = *req.Permissive
	}

	locality := s.currentLocalLocality()
	if req.ClientLocality != nil {
		locality = *req.ClientLocality
	}

	var decision models.SelectionResult
	var selection ImagePeerSelection
	if source == SourceContent {
		// Image-aware path: only peers that advertised the image as verified
		// content are handed to the engine, and the engine still applies its own
		// image and health gates to them.
		selection = s.peerTable.SelectPeerForImage(s.scoringEngine, req.Image, locality, SourceContent)
		decision = selection.SelectionResult
	} else {
		snapshots := s.peerTable.ToPeerSnapshots(permissive, req.Image)
		decision = s.scoringEngine.SelectBestPeer(snapshots, req.Image, locality)
		selection = ImagePeerSelection{
			SelectionResult: decision,
			ImageReference:  req.Image,
			Source:          SourceKubelet,
		}
	}

	if decision.IsRegistryFallback {
		s.metrics.RecordRegistryFallback(decision.FallbackReason)
		slog.Warn("registry fallback",
			"image", req.Image,
			"source", source,
			"reason", decision.Reason,
			"image_holder_count", selection.ImageHolderCount,
			"client_node", s.nodeName,
		)
	} else {
		samples := make([]observability.PeerScoreSample, 0, len(decision.CandidateScores))
		for _, breakdown := range decision.CandidateScores {
			samples = append(samples, observability.PeerScoreSample{
				PeerID:   breakdown.PeerID,
				Score:    breakdown.TotalScore,
				Eligible: breakdown.Eligible,
			})
		}
		s.metrics.RecordSelection(decision.SelectedPeerID, observability.StrategyAdaptive, samples)
		slog.Info("peer selected",
			"image", req.Image,
			"source", source,
			"winner", decision.SelectedPeerID,
			"winner_ip", selection.SelectedPeerIP,
			"image_digest", selection.SelectedImageDigest,
			"score", decision.SelectedScore,
			"candidates", len(decision.CandidateScores),
			"reason", decision.Reason,
			"client_node", s.nodeName,
		)
	}

	notice := "Kubernetes prototype: selection is advisory; Wayfinder does not intercept Kubernetes image pulls."
	if source == SourceContent {
		notice = "Selection used verified Wayfinder content: only peers that advertised this image " +
			"as digest-checked local content were eligible. Selection is advisory; no image is fetched yet."
	}

	response := SelectPeerResponse{
		Image:               req.Image,
		ClientNode:          s.nodeName,
		ClientLocality:      locality,
		SelectedPeer:        decision.SelectedPeerID,
		IsRegistryFallback:  decision.IsRegistryFallback,
		FallbackReason:      decision.FallbackReason,
		SelectedScore:       decision.SelectedScore,
		Reason:              decision.Reason,
		CandidateScores:     decision.CandidateScores,
		Notice:              notice,
		Source:              source,
		ImageHolderCount:    selection.ImageHolderCount,
		SelectedPeerIP:      selection.SelectedPeerIP,
		SelectedPeerPort:    selection.SelectedPeerPort,
		SelectedImageDigest: selection.SelectedImageDigest,
		CandidateDigests:    selection.CandidateDigests,
	}
	writeJSON(w, http.StatusOK, response)
}

// resolveSelectionSource validates the requested source and applies the default.
//
// "content" is chosen when the agent has a Wayfinder content store and the caller
// did not ask for something else. Verified content is always strict, so
// combining it with permissive is rejected rather than silently ignored.
func (s *Server) resolveSelectionSource(req SelectPeerRequest) (ImageSelectionSource, error) {
	requested := strings.TrimSpace(strings.ToLower(req.Source))
	permissive := req.Permissive != nil && *req.Permissive

	switch requested {
	case "":
		if s.ImageCatalog() == nil {
			return SourceKubelet, nil
		}
		if permissive {
			return "", errors.New(
				"permissive is not compatible with source=content: verified content is always strict. " +
					"Use source=kubelet for the permissive experiment")
		}
		return SourceContent, nil
	case string(SourceContent):
		if permissive {
			return "", errors.New(
				"permissive is not compatible with source=content: verified content is always strict. " +
					"Use source=kubelet for the permissive experiment")
		}
		return SourceContent, nil
	case string(SourceKubelet):
		return SourceKubelet, nil
	default:
		return "", fmt.Errorf("source must be %q or %q, got %q", SourceContent, SourceKubelet, req.Source)
	}
}
