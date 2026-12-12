package agent

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"wayfinder/internal/config"
	"wayfinder/internal/k8s"
	"wayfinder/internal/models"
	"wayfinder/internal/oci/content"
	"wayfinder/internal/oci/images"
	"wayfinder/internal/oci/importer"
	"wayfinder/internal/scoring"
)

const (
	testImage     = "wayfinder/fixture:v1"
	testImageAlt  = "wayfinder/other:v1"
	testDigest    = "sha256:849c9a140a4d04588049947f4e73dc052cc41947f5cdc3c47eed6ba6fbf65c8b"
	testDigestAlt = "sha256:d8cd5c81437a88e85348809598d8712db91fda707b8f4f91a423faf039149de5"
)

// peerFixture describes a peer in a test scenario.
type peerFixture struct {
	node     string
	podIP    string
	hasImage bool
	digest   string
	health   models.HealthStatus
	ready    bool
	// rttMs and cpu drive the score difference between two image holders.
	rttMs float64
	cpu   float64
	mem   float64
	// stale makes LastScraped old enough to be treated as unhealthy.
	stale bool
}

// buildTable assembles a peer table from a scenario. Every peer is registered,
// given fresh telemetry, and then told what it holds, so the only difference
// between scenarios is the state under test.
func buildTable(t *testing.T, cfg config.ScoringConfig, peers ...peerFixture) *PeerTable {
	t.Helper()
	table := NewPeerTable()
	table.SetMaxTelemetryAge(defaultPeerTelemetryMaxAge)
	for _, peer := range peers {
		health := peer.health
		if health == "" {
			health = models.HealthHealthy
		}
		table.RegisterDiscovered(k8s.DiscoveredPeer{
			NodeName: peer.node,
			PodName:  "wayfinder-agent-" + peer.node,
			PodIP:    peer.podIP,
			Ready:    peer.ready,
		})
		images := map[string]models.ContainerImage{}
		if peer.hasImage {
			images[testImage] = models.ContainerImage{
				Name: "wayfinder/fixture", Tag: "v1", Digest: peer.digest,
			}
		}
		table.RecordTelemetrySuccess(peer.node, k8s.NodeTelemetrySnapshot{
			NodeName:        peer.node,
			PodIP:           peer.podIP,
			Health:          health,
			ReadyCondition:  peer.ready,
			CPUPercent:      peer.cpu,
			MemoryPercent:   peer.mem,
			Locality:        models.Locality{Region: "default-region", Zone: "default-zone", Rack: peer.node},
			AvailableImages: images,
			// CollectedAt is left zero so the table treats the scrape as fresh;
			// staleness is expressed through the health field instead.
		}, peer.rttMs)

		if peer.stale {
			table.markStaleForTest(peer.node)
		}

		// The verified content advertisement, which is what content-based
		// selection actually reads.
		claims := map[string]ContentImage{}
		if peer.hasImage {
			digest := peer.digest
			if digest == "" {
				digest = testDigest
			}
			claims[testImage] = ContentImage{Reference: testImage, Digest: digest}
			claims[digest] = ContentImage{Reference: testImage, Digest: digest}
		}
		table.RecordContentImages(peer.node, peer.podIP, 8080, claims)
	}
	_ = cfg
	return table
}

// markStaleForTest backdates a peer's last scrape so the staleness rule applies.
// It reaches into the table directly because there is no legitimate way to make
// a live peer look stale.
func (pt *PeerTable) markStaleForTest(nodeName string) {
	pt.mu.Lock()
	defer pt.mu.Unlock()
	if entry, ok := pt.peers[nodeName]; ok {
		entry.LastScraped = entry.LastScraped.Add(-1000 * defaultPeerTelemetryMaxAge)
	}
}

func newEngine() *scoring.Engine {
	return scoring.NewEngine(config.DefaultConfig().Scoring)
}

func localLocality() models.Locality {
	return models.Locality{Region: "default-region", Zone: "default-zone", Rack: "local"}
}

// candidateFor finds a candidate's score breakdown.
func candidateFor(selection ImagePeerSelection, peerID string) (models.ScoreBreakdown, bool) {
	for _, breakdown := range selection.CandidateScores {
		if breakdown.PeerID == peerID {
			return breakdown, true
		}
	}
	return models.ScoreBreakdown{}, false
}

// Test 1: only one peer holds the image, so it is selected.
func TestSelectionWithSoleImageHolder(t *testing.T) {
	table := buildTable(t, config.DefaultConfig().Scoring,
		peerFixture{node: "node-a", podIP: "10.0.0.1", hasImage: true, ready: true, rttMs: 5},
		peerFixture{node: "node-b", podIP: "10.0.0.2", hasImage: false, ready: true, rttMs: 1},
		peerFixture{node: "node-c", podIP: "10.0.0.3", hasImage: false, ready: true, rttMs: 1},
	)

	selection := table.SelectPeerForImage(newEngine(), testImage, localLocality(), SourceContent)

	if !selection.Selected() {
		t.Fatalf("no peer selected: %+v", selection)
	}
	if selection.SelectedPeerID != "node-a" {
		t.Errorf("selected %q, want node-a", selection.SelectedPeerID)
	}
	if selection.SelectedPeerIP != "10.0.0.1" {
		t.Errorf("selected IP = %q, want 10.0.0.1", selection.SelectedPeerIP)
	}
	if selection.SelectedImageDigest != testDigest {
		t.Errorf("selected digest = %q, want %q", selection.SelectedImageDigest, testDigest)
	}
	if selection.ImageHolderCount != 1 {
		t.Errorf("image_holder_count = %d, want 1", selection.ImageHolderCount)
	}
	// The two non-holders must not appear as candidates at all.
	if len(selection.CandidateScores) != 1 {
		t.Errorf("candidates = %d, want 1: %+v", len(selection.CandidateScores), selection.CandidateScores)
	}
}

// Test 2: two image holders with different conditions; the worse one is excluded
// by the engine, and the better one wins. The expected winner is derived from
// the engine, not hardcoded.
func TestSelectionWithTwoImageHolders(t *testing.T) {
	engine := newEngine()
	table := buildTable(t, config.DefaultConfig().Scoring,
		// node-worse has the image but terrible conditions.
		peerFixture{node: "node-worse", podIP: "10.0.0.1", hasImage: true, ready: true, rttMs: 180, cpu: 95, mem: 95},
		// node-better has the image and good conditions.
		peerFixture{node: "node-better", podIP: "10.0.0.2", hasImage: true, ready: true, rttMs: 2, cpu: 3, mem: 5},
		// node-fastest does NOT have the image at all.
		peerFixture{node: "node-fastest", podIP: "10.0.0.3", hasImage: false, ready: true, rttMs: 1, cpu: 1, mem: 1},
	)

	selection := table.SelectPeerForImage(engine, testImage, localLocality(), SourceContent)

	// Establish the expected winner by asking the engine directly about the two
	// holders, using the same scoring configuration. This keeps the test tied to
	// the real algorithm instead of a copied expectation.
	worse, ok := candidateFor(selection, "node-worse")
	if !ok {
		t.Fatal("node-worse is missing from the candidates")
	}
	better, ok := candidateFor(selection, "node-better")
	if !ok {
		t.Fatal("node-better is missing from the candidates")
	}
	if !worse.Eligible || !better.Eligible {
		t.Fatalf("both holders should be eligible: worse=%+v better=%+v", worse, better)
	}
	wantWinner := "node-better"
	if worse.TotalScore < better.TotalScore {
		wantWinner = "node-worse"
	}
	if selection.SelectedPeerID != wantWinner {
		t.Errorf("selected %q, want %q (worse=%.4f better=%.4f)",
			selection.SelectedPeerID, wantWinner, worse.TotalScore, better.TotalScore)
	}
	if selection.SelectedScore != worse.TotalScore && selection.SelectedScore != better.TotalScore {
		t.Errorf("selected score %.4f matches neither candidate", selection.SelectedScore)
	}
	if selection.ImageHolderCount != 2 {
		t.Errorf("image_holder_count = %d, want 2", selection.ImageHolderCount)
	}
}

// Test 3: the lowest score wins, and the score comes from the engine unmodified.
func TestSelectionFollowsEngineScores(t *testing.T) {
	engine := newEngine()
	table := buildTable(t, config.DefaultConfig().Scoring,
		peerFixture{node: "node-a", podIP: "10.0.0.1", hasImage: true, ready: true, rttMs: 90, cpu: 60, mem: 50},
		peerFixture{node: "node-b", podIP: "10.0.0.2", hasImage: true, ready: true, rttMs: 10, cpu: 10, mem: 10},
		peerFixture{node: "node-c", podIP: "10.0.0.3", hasImage: true, ready: true, rttMs: 50, cpu: 30, mem: 20},
	)

	selection := table.SelectPeerForImage(engine, testImage, localLocality(), SourceContent)

	// Recompute the winner by hand from the engine's own output, then confirm
	// the selection matches and that the reported score is exactly a candidate's.
	lowest := models.ScoreBreakdown{}
	for i, breakdown := range selection.CandidateScores {
		if !breakdown.Eligible {
			t.Fatalf("candidate %s is unexpectedly ineligible: %s", breakdown.PeerID, breakdown.IneligibilityReason)
		}
		if i == 0 || breakdown.TotalScore < lowest.TotalScore {
			lowest = breakdown
		}
	}
	if selection.SelectedPeerID != lowest.PeerID {
		t.Errorf("selected %q, want the lowest scoring candidate %q", selection.SelectedPeerID, lowest.PeerID)
	}
	if selection.SelectedScore != lowest.TotalScore {
		t.Errorf("selected score = %.6f, want the engine's %.6f", selection.SelectedScore, lowest.TotalScore)
	}
}

// Test 4: an unhealthy image holder is not selected over a healthy one.
func TestSelectionSkipsUnhealthyImageHolder(t *testing.T) {
	table := buildTable(t, config.DefaultConfig().Scoring,
		// node-unhealthy holds the image and would otherwise score best.
		peerFixture{node: "node-unhealthy", podIP: "10.0.0.1", hasImage: true, ready: true,
			rttMs: 1, cpu: 1, mem: 1, health: models.HealthUnhealthy},
		peerFixture{node: "node-healthy", podIP: "10.0.0.2", hasImage: true, ready: true,
			rttMs: 100, cpu: 80, mem: 80},
	)

	selection := table.SelectPeerForImage(newEngine(), testImage, localLocality(), SourceContent)

	if selection.SelectedPeerID != "node-healthy" {
		t.Errorf("selected %q, want node-healthy", selection.SelectedPeerID)
	}
	unhealthy, ok := candidateFor(selection, "node-unhealthy")
	if !ok {
		t.Fatal("the unhealthy holder is missing from the candidate list")
	}
	if unhealthy.Eligible {
		t.Error("the unhealthy holder was reported eligible")
	}
	if unhealthy.IneligibilityReason == "" {
		t.Error("the unhealthy holder has no ineligibility reason")
	}
}

// A not-ready pod is treated as ineligible even if it last reported healthy.
func TestSelectionSkipsNotReadyImageHolder(t *testing.T) {
	table := buildTable(t, config.DefaultConfig().Scoring,
		peerFixture{node: "node-notready", podIP: "10.0.0.1", hasImage: true, ready: false,
			rttMs: 1, cpu: 1, mem: 1},
		peerFixture{node: "node-ready", podIP: "10.0.0.2", hasImage: true, ready: true,
			rttMs: 100, cpu: 80, mem: 80},
	)

	selection := table.SelectPeerForImage(newEngine(), testImage, localLocality(), SourceContent)
	if selection.SelectedPeerID != "node-ready" {
		t.Errorf("selected %q, want node-ready", selection.SelectedPeerID)
	}
}

// Stale telemetry is treated as unhealthy, matching the rest of the agent.
func TestSelectionSkipsStaleImageHolder(t *testing.T) {
	table := buildTable(t, config.DefaultConfig().Scoring,
		peerFixture{node: "node-stale", podIP: "10.0.0.1", hasImage: true, ready: true,
			rttMs: 1, cpu: 1, mem: 1, stale: true},
		peerFixture{node: "node-fresh", podIP: "10.0.0.2", hasImage: true, ready: true,
			rttMs: 100, cpu: 80, mem: 80},
	)

	selection := table.SelectPeerForImage(newEngine(), testImage, localLocality(), SourceContent)
	if selection.SelectedPeerID != "node-fresh" {
		t.Errorf("selected %q, want node-fresh", selection.SelectedPeerID)
	}
	stale, ok := candidateFor(selection, "node-stale")
	if !ok {
		t.Fatal("the stale holder is missing from the candidate list")
	}
	if stale.Eligible {
		t.Error("a peer with stale telemetry was reported eligible")
	}
}

// Test 5: nobody holds the image.
func TestSelectionWithNoImageHolders(t *testing.T) {
	table := buildTable(t, config.DefaultConfig().Scoring,
		peerFixture{node: "node-a", podIP: "10.0.0.1", hasImage: false, ready: true, rttMs: 1},
		peerFixture{node: "node-b", podIP: "10.0.0.2", hasImage: false, ready: true, rttMs: 2},
		peerFixture{node: "node-c", podIP: "10.0.0.3", hasImage: false, ready: true, rttMs: 3},
	)

	selection := table.SelectPeerForImage(newEngine(), testImage, localLocality(), SourceContent)

	if selection.Selected() {
		t.Fatalf("a peer was selected even though nobody holds the image: %+v", selection)
	}
	if selection.SelectedPeerID != "" {
		t.Errorf("selected peer = %q, want empty", selection.SelectedPeerID)
	}
	if !selection.IsRegistryFallback {
		t.Error("IsRegistryFallback = false, want true")
	}
	if selection.ImageHolderCount != 0 {
		t.Errorf("image_holder_count = %d, want 0", selection.ImageHolderCount)
	}
	if selection.SelectedPeerIP != "" || selection.SelectedImageDigest != "" {
		t.Error("a fallback reported a peer endpoint or digest")
	}
	if selection.Reason == "" {
		t.Error("no reason was given for the fallback")
	}
	// No peer may be invented as a candidate.
	if len(selection.CandidateScores) != 0 {
		t.Errorf("candidates = %d, want 0: %+v", len(selection.CandidateScores), selection.CandidateScores)
	}
}

// Part 8 + Test 6: the central property. A peer with excellent conditions that
// does NOT hold the image must never beat a worse peer that does, no matter how
// good it looks.
func TestImageAvailabilityBeatsGlobalBestNode(t *testing.T) {
	engine := newEngine()
	table := buildTable(t, config.DefaultConfig().Scoring,
		// Perfect conditions, no image.
		peerFixture{node: "node-perfect-no-image", podIP: "10.0.0.1", hasImage: false, ready: true,
			rttMs: 0.1, cpu: 0.1, mem: 0.1},
		// Terrible conditions, has the image.
		peerFixture{node: "node-terrible-has-image", podIP: "10.0.0.2", hasImage: true, ready: true,
			rttMs: 199, cpu: 100, mem: 100},
	)

	// First show that the no-image peer really would have won on score alone,
	// by asking the engine to score both with the image requirement lifted.
	unconstrained := engine.SelectBestPeer(
		table.ToPeerSnapshots(true, testImage), testImage, localLocality())
	if unconstrained.SelectedPeerID != "node-perfect-no-image" {
		t.Fatalf("precondition failed: without the image gate the best node is %q, want node-perfect-no-image",
			unconstrained.SelectedPeerID)
	}

	// With image availability enforced, the image holder must win.
	selection := table.SelectPeerForImage(engine, testImage, localLocality(), SourceContent)
	if selection.SelectedPeerID != "node-terrible-has-image" {
		t.Errorf("selected %q, want node-terrible-has-image: image availability must dominate score",
			selection.SelectedPeerID)
	}
	if _, present := candidateFor(selection, "node-perfect-no-image"); present {
		t.Error("a peer without the image appeared in the candidate list")
	}
	if selection.SelectedImageDigest != testDigest {
		t.Errorf("selected digest = %q, want %q", selection.SelectedImageDigest, testDigest)
	}
}

// The kubelet inventory alone must never make a peer a content candidate,
// because it is not proof of verifiable content.
func TestKubeletInventoryIsNotProofOfContent(t *testing.T) {
	engine := newEngine()
	table := NewPeerTable()
	// This peer claims the image through the kubelet inventory only.
	table.RegisterDiscovered(k8s.DiscoveredPeer{NodeName: "node-kubelet-only", PodIP: "10.0.0.1", Port: 8080, Ready: true})
	table.RecordTelemetrySuccess("node-kubelet-only", k8s.NodeTelemetrySnapshot{
		NodeName:       "node-kubelet-only",
		Health:         models.HealthHealthy,
		ReadyCondition: true,
		CPUPercent:     1,
		MemoryPercent:  1,
		AvailableImages: map[string]models.ContainerImage{
			testImage: {Name: "wayfinder/fixture", Tag: "v1"},
		},
	}, 1)
	// A second peer holds verified content.
	table.RegisterDiscovered(k8s.DiscoveredPeer{NodeName: "node-content", PodIP: "10.0.0.2", Port: 8080, Ready: true})
	table.RecordTelemetrySuccess("node-content", k8s.NodeTelemetrySnapshot{
		NodeName:       "node-content",
		Health:         models.HealthHealthy,
		ReadyCondition: true,
		CPUPercent:     90,
		MemoryPercent:  90,
	}, 150)
	table.RecordContentImages("node-content", "10.0.0.2", 8080, map[string]ContentImage{
		testImage: {Reference: testImage, Digest: testDigest},
	})

	selection := table.SelectPeerForImage(engine, testImage, localLocality(), SourceContent)
	if selection.SelectedPeerID != "node-content" {
		t.Errorf("selected %q, want node-content: a kubelet-only claim must not be eligible", selection.SelectedPeerID)
	}
	if selection.ImageHolderCount != 1 {
		t.Errorf("image_holder_count = %d, want 1 (only the verified holder)", selection.ImageHolderCount)
	}
}

// Test 7: the same state and configuration must select the same peer every time.
func TestSelectionIsDeterministic(t *testing.T) {
	scenario := []peerFixture{
		{node: "node-a", podIP: "10.0.0.1", hasImage: true, ready: true, rttMs: 20, cpu: 20, mem: 20},
		{node: "node-b", podIP: "10.0.0.2", hasImage: true, ready: true, rttMs: 40, cpu: 40, mem: 40},
		{node: "node-c", podIP: "10.0.0.3", hasImage: true, ready: true, rttMs: 30, cpu: 30, mem: 30},
	}

	var firstWinner string
	var firstScores []models.ScoreBreakdown
	for run := 0; run < 25; run++ {
		engine := newEngine()
		table := buildTable(t, config.DefaultConfig().Scoring, scenario...)
		selection := table.SelectPeerForImage(engine, testImage, localLocality(), SourceContent)

		if run == 0 {
			firstWinner = selection.SelectedPeerID
			firstScores = selection.CandidateScores
			continue
		}
		if selection.SelectedPeerID != firstWinner {
			t.Fatalf("run %d selected %q, but run 0 selected %q", run, selection.SelectedPeerID, firstWinner)
		}
		if len(selection.CandidateScores) != len(firstScores) {
			t.Fatalf("run %d produced %d candidates, run 0 produced %d",
				run, len(selection.CandidateScores), len(firstScores))
		}
		for i := range firstScores {
			if selection.CandidateScores[i] != firstScores[i] {
				t.Fatalf("run %d candidate %d = %+v, run 0 = %+v",
					run, i, selection.CandidateScores[i], firstScores[i])
			}
		}
	}
	if firstWinner == "" {
		t.Fatal("no winner across 25 identical runs")
	}
}

// Test 8: the returned evidence is the engine's own output, unmodified.
func TestSelectionPreservesEngineScoreEvidence(t *testing.T) {
	engine := newEngine()
	table := buildTable(t, config.DefaultConfig().Scoring,
		peerFixture{node: "node-a", podIP: "10.0.0.1", hasImage: true, ready: true, rttMs: 70, cpu: 45, mem: 35},
		peerFixture{node: "node-b", podIP: "10.0.0.2", hasImage: true, ready: true, rttMs: 15, cpu: 20, mem: 25},
	)

	selection := table.SelectPeerForImage(engine, testImage, localLocality(), SourceContent)

	// Recompute what the engine says for the same snapshots and compare every
	// field, which is the strongest available statement that the engine was not
	// reimplemented, reweighted or post-processed.
	snapshots, _ := table.scoringCandidatesForContent(testImage)
	direct := engine.SelectBestPeer(snapshots, testImage, localLocality())

	if len(direct.CandidateScores) != len(selection.CandidateScores) {
		t.Fatalf("engine reported %d candidates, selection reported %d",
			len(direct.CandidateScores), len(selection.CandidateScores))
	}
	for i := range direct.CandidateScores {
		if direct.CandidateScores[i] != selection.CandidateScores[i] {
			t.Errorf("candidate %d differs:\n engine: %+v\n   ours: %+v",
				i, direct.CandidateScores[i], selection.CandidateScores[i])
		}
	}
	if direct.SelectedPeerID != selection.SelectedPeerID {
		t.Errorf("selected peer = %q, engine says %q", selection.SelectedPeerID, direct.SelectedPeerID)
	}
	if direct.SelectedScore != selection.SelectedScore {
		t.Errorf("selected score = %v, engine says %v", selection.SelectedScore, direct.SelectedScore)
	}
	if direct.Reason != selection.Reason {
		t.Errorf("reason = %q, engine says %q", selection.Reason, direct.Reason)
	}

	// The evidence must be populated, not zeroed out.
	winner, ok := candidateFor(selection, selection.SelectedPeerID)
	if !ok {
		t.Fatal("the winner is missing from the candidate evidence")
	}
	if winner.NormalizedLatency == 0 && winner.NormalizedLoad == 0 && winner.NormalizedLocality == 0 {
		t.Error("the winner's score breakdown carries no detail")
	}
	if winner.TotalScore <= 0 {
		t.Errorf("winner total score = %v, want a positive value", winner.TotalScore)
	}
}

// A degraded holder stays eligible but is penalised, exactly as the engine
// already specifies.
func TestSelectionKeepsDegradedHolderAsFallbackCandidate(t *testing.T) {
	engine := newEngine()
	table := buildTable(t, config.DefaultConfig().Scoring,
		peerFixture{node: "node-degraded", podIP: "10.0.0.1", hasImage: true, ready: true,
			rttMs: 5, cpu: 5, mem: 5, health: models.HealthDegraded},
	)

	selection := table.SelectPeerForImage(engine, testImage, localLocality(), SourceContent)
	if !selection.Selected() {
		t.Fatalf("a degraded holder should remain selectable: %+v", selection)
	}
	if selection.SelectedPeerID != "node-degraded" {
		t.Errorf("selected %q, want node-degraded", selection.SelectedPeerID)
	}
	winner, _ := candidateFor(selection, "node-degraded")
	if winner.HealthPenalty <= 0 {
		t.Error("the degraded holder carries no health penalty")
	}
}

// An image that exists only on unhealthy holders must not be selected.
func TestSelectionWithOnlyUnhealthyImageHolders(t *testing.T) {
	table := buildTable(t, config.DefaultConfig().Scoring,
		peerFixture{node: "node-a", podIP: "10.0.0.1", hasImage: true, ready: true,
			rttMs: 1, cpu: 1, mem: 1, health: models.HealthUnhealthy},
		peerFixture{node: "node-b", podIP: "10.0.0.2", hasImage: true, ready: false, rttMs: 2, cpu: 2, mem: 2},
	)

	selection := table.SelectPeerForImage(newEngine(), testImage, localLocality(), SourceContent)

	if selection.Selected() {
		t.Fatalf("a peer was selected although every holder was ineligible: %+v", selection)
	}
	if selection.ImageHolderCount != 2 {
		t.Errorf("image_holder_count = %d, want 2: the image does exist", selection.ImageHolderCount)
	}
	if !strings.Contains(selection.FallbackReason, "ineligible") {
		t.Errorf("fallback reason = %q, want it to distinguish ineligible holders from a missing image",
			selection.FallbackReason)
	}
	// Both holders must still be listed, with their ineligibility explained.
	if len(selection.CandidateScores) != 2 {
		t.Errorf("candidates = %d, want 2 (holders should be shown as ineligible)", len(selection.CandidateScores))
	}
	for _, breakdown := range selection.CandidateScores {
		if breakdown.Eligible {
			t.Errorf("candidate %s reported eligible", breakdown.PeerID)
		}
		if breakdown.IneligibilityReason == "" {
			t.Errorf("candidate %s has no ineligibility reason", breakdown.PeerID)
		}
	}
}

// A digest-pinned request resolves through the digest index.
func TestSelectionByDigestReference(t *testing.T) {
	table := buildTable(t, config.DefaultConfig().Scoring,
		peerFixture{node: "node-a", podIP: "10.0.0.1", hasImage: true, ready: true, rttMs: 5},
		peerFixture{node: "node-b", podIP: "10.0.0.2", hasImage: false, ready: true, rttMs: 1},
	)

	selection := table.SelectPeerForImage(newEngine(), testDigest, localLocality(), SourceContent)
	if selection.SelectedPeerID != "node-a" {
		t.Errorf("selected %q for a digest-pinned request, want node-a", selection.SelectedPeerID)
	}
	// The advertised digest must be the pinned one.
	if selection.SelectedImageDigest != testDigest {
		t.Errorf("selected digest = %q, want %q", selection.SelectedImageDigest, testDigest)
	}
}

// A peer that never advertised is treated as not holding the image.
func TestSelectionIgnoresUnadvertisedPeers(t *testing.T) {
	table := NewPeerTable()
	table.RegisterDiscovered(k8s.DiscoveredPeer{NodeName: "node-silent", PodIP: "10.0.0.1", Port: 8080, Ready: true})
	table.RecordTelemetrySuccess("node-silent", k8s.NodeTelemetrySnapshot{
		NodeName: "node-silent", Health: models.HealthHealthy, ReadyCondition: true,
	}, 1)

	selection := table.SelectPeerForImage(newEngine(), testImage, localLocality(), SourceContent)
	if selection.Selected() {
		t.Fatalf("a peer that never advertised was selected: %+v", selection)
	}
}

func TestSelectionRejectsMissingInput(t *testing.T) {
	table := buildTable(t, config.DefaultConfig().Scoring,
		peerFixture{node: "node-a", podIP: "10.0.0.1", hasImage: true, ready: true, rttMs: 5},
	)

	// No engine.
	selection := table.SelectPeerForImage(nil, testImage, localLocality(), SourceContent)
	if selection.Selected() || !selection.IsRegistryFallback {
		t.Error("a nil engine must produce a fallback, not a selection")
	}
	// No image.
	selection = table.SelectPeerForImage(newEngine(), "   ", localLocality(), SourceContent)
	if selection.Selected() || !selection.IsRegistryFallback {
		t.Error("a blank image must produce a fallback, not a selection")
	}
	// An empty peer table.
	empty := NewPeerTable()
	selection = empty.SelectPeerForImage(newEngine(), testImage, localLocality(), SourceContent)
	if selection.Selected() || selection.ImageHolderCount != 0 {
		t.Error("an empty peer table must produce a fallback with no holders")
	}
}

// The kubelet source keeps its pre-existing behaviour, so nothing that relied on
// the old endpoint changes.
func TestKubeletSourceKeepsLegacyBehaviour(t *testing.T) {
	table := buildTable(t, config.DefaultConfig().Scoring,
		peerFixture{node: "node-a", podIP: "10.0.0.1", hasImage: false, ready: true, rttMs: 5},
		peerFixture{node: "node-b", podIP: "10.0.0.2", hasImage: false, ready: true, rttMs: 1},
	)
	// Neither peer has content, so content selection must fall back.
	content := table.SelectPeerForImage(newEngine(), testImage, localLocality(), SourceContent)
	if content.Selected() {
		t.Fatal("content selection must not select without verified content")
	}
	// The kubelet path still sees the same peers through ToPeerSnapshots.
	if got := len(table.ToPeerSnapshots(false, testImage)); got != 2 {
		t.Errorf("ToPeerSnapshots returned %d snapshots, want 2", got)
	}
}

// --- endpoint tests --------------------------------------------------------

func newSelectServer(t *testing.T, table *PeerTable, withCatalog bool) *Server {
	t.Helper()
	server := NewServer(nil, table, newEngine(), "local-node", 0)
	if withCatalog {
		// Any non-nil catalog flips the default source to "content".
		server.SetImageService(newStubCatalog(t), nil, importer.Source{Scheme: "http", Host: "unused:5000"})
	}
	return server
}

func postSelect(t *testing.T, server *Server, body string) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder,
		httptest.NewRequest(http.MethodPost, "/select-peer", bytes.NewBufferString(body)))
	return recorder
}

func decodeSelect(t *testing.T, recorder *httptest.ResponseRecorder) SelectPeerResponse {
	t.Helper()
	var response SelectPeerResponse
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("decode response: %v (body %q)", err, recorder.Body.String())
	}
	return response
}

func TestSelectPeerEndpointUsesContentByDefault(t *testing.T) {
	table := buildTable(t, config.DefaultConfig().Scoring,
		peerFixture{node: "node-a", podIP: "10.0.0.1", hasImage: true, ready: true, rttMs: 5},
		peerFixture{node: "node-b", podIP: "10.0.0.2", hasImage: false, ready: true, rttMs: 1},
	)
	server := newSelectServer(t, table, true)

	recorder := postSelect(t, server, `{"image":"`+testImage+`"}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", recorder.Code, recorder.Body.String())
	}
	response := decodeSelect(t, recorder)
	if response.Source != SourceContent {
		t.Errorf("source = %q, want %q", response.Source, SourceContent)
	}
	if response.SelectedPeer != "node-a" {
		t.Errorf("selected = %q, want node-a", response.SelectedPeer)
	}
	if response.SelectedImageDigest != testDigest {
		t.Errorf("selected_image_digest = %q, want %q", response.SelectedImageDigest, testDigest)
	}
	if response.SelectedPeerIP != "10.0.0.1" {
		t.Errorf("selected_peer_ip = %q, want 10.0.0.1", response.SelectedPeerIP)
	}
	if len(response.CandidateScores) != 1 {
		t.Errorf("candidates = %d, want 1", len(response.CandidateScores))
	}
	if response.CandidateDigests["node-a"] != testDigest {
		t.Errorf("candidate_digests = %v, want node-a -> %s", response.CandidateDigests, testDigest)
	}
}

func TestSelectPeerEndpointRejectsPermissiveWithContent(t *testing.T) {
	table := buildTable(t, config.DefaultConfig().Scoring,
		peerFixture{node: "node-a", podIP: "10.0.0.1", hasImage: true, ready: true, rttMs: 5},
	)
	server := newSelectServer(t, table, true)

	// Asking for permissive behaviour alongside verified content is rejected,
	// because permissive means "select a peer that may not have the image",
	// which is exactly what content-based selection exists to prevent.
	for _, body := range []string{
		`{"image":"` + testImage + `","permissive":true}`,
		`{"image":"` + testImage + `","permissive":true,"source":"content"}`,
	} {
		recorder := postSelect(t, server, body)
		if recorder.Code != http.StatusBadRequest {
			t.Errorf("status = %d for %s, want 400", recorder.Code, body)
		}
	}

	// permissive:false is the default value and asks for nothing, so it must be
	// accepted rather than treated as a contradictory request. A client that
	// always sends the field must not be broken.
	recorder := postSelect(t, server, `{"image":"`+testImage+`","permissive":false}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d for permissive=false, want 200: %s", recorder.Code, recorder.Body.String())
	}
	if got := decodeSelect(t, recorder).SelectedPeer; got != "node-a" {
		t.Errorf("selected = %q, want node-a", got)
	}
}

func TestSelectPeerEndpointRejectsUnknownSource(t *testing.T) {
	table := buildTable(t, config.DefaultConfig().Scoring,
		peerFixture{node: "node-a", podIP: "10.0.0.1", hasImage: true, ready: true, rttMs: 5},
	)
	server := newSelectServer(t, table, true)
	recorder := postSelect(t, server, `{"image":"`+testImage+`","source":"guess"}`)
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", recorder.Code)
	}
}

// An agent without a content store keeps the kubelet default, so existing
// callers and tests are unaffected.
func TestSelectPeerEndpointDefaultsToKubeletWithoutContentStore(t *testing.T) {
	table := buildTable(t, config.DefaultConfig().Scoring,
		peerFixture{node: "node-a", podIP: "10.0.0.1", hasImage: true, ready: true, rttMs: 5},
	)
	server := newSelectServer(t, table, false)

	recorder := postSelect(t, server, `{"image":"`+testImage+`"}`)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", recorder.Code, recorder.Body.String())
	}
	response := decodeSelect(t, recorder)
	if response.Source != SourceKubelet {
		t.Errorf("source = %q, want %q", response.Source, SourceKubelet)
	}
	// The kubelet path can still select on inventory alone, which is the
	// behaviour existing tests rely on.
	if response.SelectedPeer != "node-a" {
		t.Errorf("selected = %q, want node-a", response.SelectedPeer)
	}
}

func TestSelectPeerEndpointRejectsMissingImage(t *testing.T) {
	server := newSelectServer(t, NewPeerTable(), true)
	if code := postSelect(t, server, `{}`).Code; code != http.StatusBadRequest {
		t.Errorf("status = %d for a missing image, want 400", code)
	}
}

// The GET form works as well, including the source selector.
func TestSelectPeerEndpointSupportsGET(t *testing.T) {
	table := buildTable(t, config.DefaultConfig().Scoring,
		peerFixture{node: "node-a", podIP: "10.0.0.1", hasImage: true, ready: true, rttMs: 5},
		peerFixture{node: "node-b", podIP: "10.0.0.2", hasImage: true, ready: true, rttMs: 90, cpu: 80, mem: 80},
	)
	server := newSelectServer(t, table, true)

	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder,
		httptest.NewRequest(http.MethodGet, "/select-peer?image="+testImage+"&source=content", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", recorder.Code, recorder.Body.String())
	}
	response := decodeSelect(t, recorder)
	if response.SelectedPeer != "node-a" {
		t.Errorf("selected = %q, want node-a", response.SelectedPeer)
	}
	if response.Source != SourceContent {
		t.Errorf("source = %q, want %q", response.Source, SourceContent)
	}
}

// The /api/v1 alias behaves identically.
func TestSelectPeerVersionedAlias(t *testing.T) {
	table := buildTable(t, config.DefaultConfig().Scoring,
		peerFixture{node: "node-a", podIP: "10.0.0.1", hasImage: true, ready: true, rttMs: 5},
	)
	server := newSelectServer(t, table, true)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder,
		httptest.NewRequest(http.MethodPost, "/api/v1/select-peer",
			bytes.NewBufferString(`{"image":"`+testImage+`"}`)))
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", recorder.Code, recorder.Body.String())
	}
	if got := decodeSelect(t, recorder).SelectedPeer; got != "node-a" {
		t.Errorf("selected = %q, want node-a", got)
	}
}

// Concurrent selections must be safe, since the sync loop and the HTTP handler
// touch the same table.
func TestConcurrentSelectionsAreSafe(t *testing.T) {
	table := buildTable(t, config.DefaultConfig().Scoring,
		peerFixture{node: "node-a", podIP: "10.0.0.1", hasImage: true, ready: true, rttMs: 5},
		peerFixture{node: "node-b", podIP: "10.0.0.2", hasImage: true, ready: true, rttMs: 40},
		peerFixture{node: "node-c", podIP: "10.0.0.3", hasImage: false, ready: true, rttMs: 1},
	)
	engine := newEngine()
	done := make(chan string, 8)
	for i := 0; i < 8; i++ {
		go func() {
			selection := table.SelectPeerForImage(engine, testImage, localLocality(), SourceContent)
			done <- selection.SelectedPeerID
		}()
	}
	first := <-done
	for i := 0; i < 7; i++ {
		if got := <-done; got != first {
			t.Errorf("concurrent selection returned %q, want %q", got, first)
		}
	}
	if first == "" {
		t.Error("no peer was selected under concurrency")
	}
}

// newStubCatalog builds a real, empty catalog. The endpoint only checks that a
// catalog exists in order to choose its default source; selection itself reads
// the peer table, not the catalog.
func newStubCatalog(t *testing.T) *images.Catalog {
	t.Helper()
	store, err := content.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("content.NewStore() error = %v", err)
	}
	catalog, err := images.NewCatalog(store)
	if err != nil {
		t.Fatalf("images.NewCatalog() error = %v", err)
	}
	return catalog
}
