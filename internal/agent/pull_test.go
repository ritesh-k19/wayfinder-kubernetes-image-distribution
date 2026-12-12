package agent

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"wayfinder/internal/config"
	"wayfinder/internal/k8s"
	"wayfinder/internal/models"
	"wayfinder/internal/oci"
	"wayfinder/internal/oci/content"
	"wayfinder/internal/oci/fixture"
	"wayfinder/internal/oci/importer"
	"wayfinder/internal/oci/registry"
	"wayfinder/internal/scoring"
)

// Misbehaviours a fake peer can be told to exhibit. Healthy traffic is handled by
// the production registry handler; only these cases are intercepted, so the tests
// exercise the real fetch and verification path.
const (
	peerModeHealthy = int32(iota)
	peerModeWrongManifest
	peerModeCorruptLayer
	peerModeMissingLayer
	peerModeMissingManifest
	peerModeTruncated
)

// peerServer is a fake peer that serves OCI content from a real content store
// using the same registry handler the agent mounts.
type peerServer struct {
	server *httptest.Server
	image  *fixture.Image
	mode   atomic.Int32

	mu            sync.Mutex
	manifestPaths []string
}

func newPeerServer(t *testing.T, mode int32) *peerServer {
	t.Helper()
	image, err := fixture.Build()
	if err != nil {
		t.Fatalf("fixture.Build() error = %v", err)
	}
	store, err := content.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("content.NewStore() error = %v", err)
	}
	if _, err := fixture.Ensure(store); err != nil {
		t.Fatalf("fixture.Ensure() error = %v", err)
	}
	handler, err := registry.NewHandler(store, nil)
	if err != nil {
		t.Fatalf("registry.NewHandler() error = %v", err)
	}
	peer := &peerServer{image: image}
	peer.mode.Store(mode)
	peer.server = httptest.NewServer(http.HandlerFunc(peer.serve(handler)))
	t.Cleanup(peer.server.Close)
	return peer
}

func (p *peerServer) serve(next http.Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		isManifest := strings.Contains(path, "/manifests/")
		isLayer := strings.Contains(path, "/blobs/") &&
			strings.HasSuffix(path, p.image.Layers[0].Digest.Encoded())

		if isManifest {
			p.mu.Lock()
			p.manifestPaths = append(p.manifestPaths, path)
			p.mu.Unlock()
		}

		switch p.mode.Load() {
		case peerModeMissingManifest:
			if isManifest {
				w.WriteHeader(http.StatusNotFound)
				return
			}
		case peerModeWrongManifest:
			if isManifest {
				// Advertise the genuine digest but serve different bytes: the
				// classic substitution attempt.
				w.Header().Set("Docker-Content-Digest", p.image.Manifest.Digest.String())
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"schemaVersion":2,"mediaType":"` +
					oci.MediaTypeOCIManifest + `","config":{"mediaType":"` +
					oci.MediaTypeOCIConfig + `","digest":"` +
					oci.DigestOf([]byte("c")).String() + `","size":1},"layers":[]}`))
				return
			}
		case peerModeCorruptLayer:
			if isLayer {
				// Same length, different bytes: only verification can catch it.
				body := make([]byte, len(p.image.LayerBytes[0]))
				copy(body, p.image.LayerBytes[0])
				for i := range body {
					body[i] ^= 0xff
				}
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(body)
				return
			}
		case peerModeMissingLayer:
			if isLayer {
				w.WriteHeader(http.StatusNotFound)
				return
			}
		case peerModeTruncated:
			if isLayer {
				half := len(p.image.LayerBytes[0]) / 2
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(p.image.LayerBytes[0][:half])
				return
			}
		}

		next.ServeHTTP(w, r)
	}
}

func (p *peerServer) hostPort(t *testing.T) (string, int) {
	t.Helper()
	host, portText, err := net.SplitHostPort(p.server.Listener.Addr().String())
	if err != nil {
		t.Fatalf("split listener address: %v", err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatalf("parse port: %v", err)
	}
	return host, port
}

func (p *peerServer) requestedManifestPaths() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.manifestPaths...)
}

// deadPeer returns a host and port that nothing is listening on.
func deadPeer(t *testing.T) (string, int) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve a port: %v", err)
	}
	host, portText, _ := net.SplitHostPort(listener.Addr().String())
	port, _ := strconv.Atoi(portText)
	if err := listener.Close(); err != nil {
		t.Fatalf("close reserved listener: %v", err)
	}
	return host, port
}

// pullerFixture wires a peer table, an empty local store and an ImagePuller.
type pullerFixture struct {
	table  *PeerTable
	store  *content.Store
	puller *ImagePuller
	image  *fixture.Image
}

func newPullerFixture(t *testing.T) *pullerFixture {
	t.Helper()
	image, err := fixture.Build()
	if err != nil {
		t.Fatalf("fixture.Build() error = %v", err)
	}
	// The local store starts empty, so everything must genuinely be fetched.
	store, err := content.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("content.NewStore() error = %v", err)
	}
	imp, err := importer.New(store, importer.Options{})
	if err != nil {
		t.Fatalf("importer.New() error = %v", err)
	}
	engine := scoring.NewEngine(config.DefaultConfig().Scoring)
	table := NewPeerTable()
	puller, err := NewImagePuller(table, engine, imp, func() models.Locality {
		return models.Locality{Region: "default-region", Zone: "default-zone", Rack: "local"}
	}, 20*time.Second, nil)
	if err != nil {
		t.Fatalf("NewImagePuller() error = %v", err)
	}
	return &pullerFixture{table: table, store: store, puller: puller, image: image}
}

// addPeer registers a peer, optionally holding the image, pointing at an endpoint.
func (f *pullerFixture) addPeer(t *testing.T, node, host string, port int, holdIt bool, rttMs, cpu float64, health models.HealthStatus) {
	t.Helper()
	if health == "" {
		health = models.HealthHealthy
	}
	f.table.RegisterDiscovered(k8s.DiscoveredPeer{
		NodeName: node, PodName: "agent-" + node, PodIP: host, Port: port, Ready: true,
	})
	f.table.RecordTelemetrySuccess(node, k8s.NodeTelemetrySnapshot{
		NodeName:       node,
		PodIP:          host,
		Health:         health,
		ReadyCondition: true,
		CPUPercent:     cpu,
		MemoryPercent:  cpu,
		Locality:       models.Locality{Region: "default-region", Zone: "default-zone", Rack: node},
	}, rttMs)

	claims := map[string]ContentImage{}
	if holdIt {
		digest := f.image.Manifest.Digest.String()
		claims[testImage] = ContentImage{Reference: testImage, Digest: digest}
		claims[digest] = ContentImage{Reference: testImage, Digest: digest}
	}
	f.table.RecordContentImages(node, host, port, claims)
}

// assertVerifiedImage checks the local store holds the whole verified image,
// reading every blob back through the store's verifying path.
func (f *pullerFixture) assertVerifiedImage(t *testing.T) {
	t.Helper()

	descriptor, err := f.store.ResolveDescriptor("wayfinder/fixture", "v1")
	if err != nil {
		t.Fatalf("the image was not tagged in the local store: %v", err)
	}
	if descriptor.Digest != f.image.Manifest.Digest {
		t.Errorf("stored manifest digest = %s, want %s", descriptor.Digest, f.image.Manifest.Digest)
	}

	for _, digest := range []oci.Digest{
		f.image.Manifest.Digest,
		f.image.Config.Digest,
		f.image.Layers[0].Digest,
	} {
		if !f.store.Has(digest) {
			t.Errorf("blob %s is not in the local store", digest)
			continue
		}
		if _, err := f.store.ReadAll(digest, true); err != nil {
			t.Errorf("blob %s failed verification: %v", digest, err)
		}
	}

	manifestBytes, err := f.store.ReadAll(descriptor.Digest, true)
	if err != nil {
		t.Fatalf("read stored manifest: %v", err)
	}
	manifest, err := oci.ParseAndVerifyManifest(manifestBytes, descriptor.Digest)
	if err != nil {
		t.Fatalf("stored manifest is invalid: %v", err)
	}
	if manifest.ConfigDescriptor().Digest != f.image.Config.Digest {
		t.Errorf("stored config digest = %s, want %s", manifest.ConfigDescriptor().Digest, f.image.Config.Digest)
	}
	layers := manifest.LayerDescriptors()
	if len(layers) != 1 || layers[0].Digest != f.image.Layers[0].Digest {
		t.Errorf("stored layer digests = %v, want [%s]", layers, f.image.Layers[0].Digest)
	}
}

// corruptLocalBlob rewrites a stored blob without updating its digest.
func corruptLocalBlob(t *testing.T, store *content.Store, digest oci.Digest, replacement []byte) {
	t.Helper()
	path := filepath.Join(store.Root(), "blobs", oci.DigestAlgorithmSHA256, digest.Encoded())
	if err := os.WriteFile(path, replacement, 0o644); err != nil {
		t.Fatalf("corrupt blob %s: %v", digest, err)
	}
}

// Test 1: successful selected-peer pull.
func TestPullFromSelectedPeerSucceeds(t *testing.T) {
	f := newPullerFixture(t)

	best := newPeerServer(t, peerModeHealthy)
	bestHost, bestPort := best.hostPort(t)
	worse := newPeerServer(t, peerModeHealthy)
	worseHost, worsePort := worse.hostPort(t)

	f.addPeer(t, "peer-best", bestHost, bestPort, true, 2, 5, "")
	f.addPeer(t, "peer-worse", worseHost, worsePort, true, 150, 90, "")

	result := f.puller.PullImage(context.Background(), testImage)

	if !result.Succeeded {
		t.Fatalf("pull failed: %+v", result)
	}
	if len(result.Attempts) != 1 {
		t.Fatalf("attempts = %d, want 1: %+v", len(result.Attempts), result.Attempts)
	}
	attempt := result.Attempts[0]
	if attempt.PeerID != "peer-best" {
		t.Errorf("used peer %q, want peer-best", attempt.PeerID)
	}
	if !attempt.Succeeded {
		t.Errorf("attempt reported failure: %s", attempt.Error)
	}
	if result.Source != "peer:peer-best" {
		t.Errorf("source = %q, want peer:peer-best", result.Source)
	}
	if result.ManifestDigest != f.image.Manifest.Digest.String() {
		t.Errorf("manifest digest = %q, want %q", result.ManifestDigest, f.image.Manifest.Digest)
	}
	if result.ConfigDigest != f.image.Config.Digest.String() {
		t.Errorf("config digest = %q, want %q", result.ConfigDigest, f.image.Config.Digest)
	}
	if len(result.LayerDigests) != 1 || result.LayerDigests[0] != f.image.Layers[0].Digest.String() {
		t.Errorf("layer digests = %v, want [%s]", result.LayerDigests, f.image.Layers[0].Digest)
	}
	if result.RegistryFallback {
		t.Error("RegistryFallback = true on a successful pull")
	}
	if len(worse.requestedManifestPaths()) != 0 {
		t.Errorf("the runner-up peer was contacted: %v", worse.requestedManifestPaths())
	}
	f.assertVerifiedImage(t)
}

// Test 2: the selected peer is unavailable, so the next scored peer is used.
func TestPullFallsBackWhenSelectedPeerIsDown(t *testing.T) {
	f := newPullerFixture(t)

	deadHost, deadPort := deadPeer(t)
	f.addPeer(t, "peer-dead", deadHost, deadPort, true, 1, 1, "")

	backup := newPeerServer(t, peerModeHealthy)
	backupHost, backupPort := backup.hostPort(t)
	f.addPeer(t, "peer-backup", backupHost, backupPort, true, 120, 60, "")

	result := f.puller.PullImage(context.Background(), testImage)

	if !result.Succeeded {
		t.Fatalf("pull did not recover via fallback: %+v", result)
	}
	if len(result.Attempts) != 2 {
		t.Fatalf("attempts = %d, want 2: %+v", len(result.Attempts), result.Attempts)
	}
	first := result.Attempts[0]
	if first.PeerID != "peer-dead" {
		t.Errorf("first attempt = %q, want peer-dead (the lowest score)", first.PeerID)
	}
	if first.Succeeded {
		t.Error("the dead peer was reported as succeeding")
	}
	if first.ErrorKind != "connection" {
		t.Errorf("dead peer error kind = %q, want connection", first.ErrorKind)
	}
	second := result.Attempts[1]
	if second.PeerID != "peer-backup" {
		t.Errorf("second attempt = %q, want peer-backup", second.PeerID)
	}
	if !second.Succeeded {
		t.Errorf("the backup peer failed: %s", second.Error)
	}
	if result.Source != "peer:peer-backup" {
		t.Errorf("source = %q, want peer:peer-backup", result.Source)
	}
	f.assertVerifiedImage(t)
}

// Test 3: the selected peer serves a manifest that does not match its digest.
func TestPullRejectsWrongManifestDigestAndFallsBack(t *testing.T) {
	f := newPullerFixture(t)

	liar := newPeerServer(t, peerModeWrongManifest)
	liarHost, liarPort := liar.hostPort(t)
	f.addPeer(t, "peer-liar", liarHost, liarPort, true, 1, 1, "")

	honest := newPeerServer(t, peerModeHealthy)
	honestHost, honestPort := honest.hostPort(t)
	f.addPeer(t, "peer-honest", honestHost, honestPort, true, 100, 50, "")

	result := f.puller.PullImage(context.Background(), testImage)

	if !result.Succeeded {
		t.Fatalf("pull failed: %+v", result)
	}
	if len(result.Attempts) != 2 {
		t.Fatalf("attempts = %d, want 2: %+v", len(result.Attempts), result.Attempts)
	}
	if result.Attempts[0].PeerID != "peer-liar" || result.Attempts[0].Succeeded {
		t.Fatalf("the lying peer should have been tried first and failed: %+v", result.Attempts[0])
	}
	if result.Attempts[0].ErrorKind != "verification" {
		t.Errorf("lying peer error kind = %q, want verification", result.Attempts[0].ErrorKind)
	}
	if !result.Attempts[1].Succeeded {
		t.Errorf("the honest peer should have served the image: %+v", result.Attempts[1])
	}
	if result.ManifestDigest != f.image.Manifest.Digest.String() {
		t.Errorf("manifest digest = %q, want %q", result.ManifestDigest, f.image.Manifest.Digest)
	}
	f.assertVerifiedImage(t)
}

// Test 4: the manifest is valid but a layer is corrupt.
func TestPullRejectsCorruptLayerAndFallsBack(t *testing.T) {
	f := newPullerFixture(t)

	corrupt := newPeerServer(t, peerModeCorruptLayer)
	corruptHost, corruptPort := corrupt.hostPort(t)
	f.addPeer(t, "peer-corrupt", corruptHost, corruptPort, true, 1, 1, "")

	good := newPeerServer(t, peerModeHealthy)
	goodHost, goodPort := good.hostPort(t)
	f.addPeer(t, "peer-good", goodHost, goodPort, true, 130, 70, "")

	result := f.puller.PullImage(context.Background(), testImage)

	if !result.Succeeded {
		t.Fatalf("pull failed: %+v", result)
	}
	if len(result.Attempts) != 2 {
		t.Fatalf("attempts = %d, want 2: %+v", len(result.Attempts), result.Attempts)
	}
	if result.Attempts[0].ErrorKind != "verification" {
		t.Errorf("corrupt-layer peer error kind = %q, want verification", result.Attempts[0].ErrorKind)
	}
	if !result.Attempts[1].Succeeded {
		t.Fatalf("the healthy peer should have served the image: %+v", result.Attempts[1])
	}
	f.assertVerifiedImage(t)
}

// A truncated layer is rejected too: a 200 with half a body is not success.
func TestPullRejectsTruncatedLayer(t *testing.T) {
	f := newPullerFixture(t)

	truncating := newPeerServer(t, peerModeTruncated)
	host, port := truncating.hostPort(t)
	good := newPeerServer(t, peerModeHealthy)
	goodHost, goodPort := good.hostPort(t)

	f.addPeer(t, "peer-truncating", host, port, true, 1, 1, "")
	f.addPeer(t, "peer-good", goodHost, goodPort, true, 140, 75, "")

	result := f.puller.PullImage(context.Background(), testImage)
	if !result.Succeeded {
		t.Fatalf("pull failed: %+v", result)
	}
	if len(result.Attempts) != 2 {
		t.Fatalf("attempts = %d, want 2: %+v", len(result.Attempts), result.Attempts)
	}
	if result.Attempts[0].Succeeded {
		t.Error("a truncated layer was accepted")
	}
}

// A missing layer blob is rejected.
func TestPullRejectsMissingLayerAndFallsBack(t *testing.T) {
	f := newPullerFixture(t)

	missing := newPeerServer(t, peerModeMissingLayer)
	host, port := missing.hostPort(t)
	good := newPeerServer(t, peerModeHealthy)
	goodHost, goodPort := good.hostPort(t)

	f.addPeer(t, "peer-missing", host, port, true, 1, 1, "")
	f.addPeer(t, "peer-good", goodHost, goodPort, true, 140, 75, "")

	result := f.puller.PullImage(context.Background(), testImage)
	if !result.Succeeded {
		t.Fatalf("pull failed: %+v", result)
	}
	if len(result.Attempts) != 2 {
		t.Fatalf("attempts = %d, want 2", len(result.Attempts))
	}
	if result.Attempts[0].ErrorKind != "missing" {
		t.Errorf("error kind = %q, want missing", result.Attempts[0].ErrorKind)
	}
}

// A peer that 404s the manifest is rejected.
func TestPullRejectsMissingManifestAndFallsBack(t *testing.T) {
	f := newPullerFixture(t)

	empty := newPeerServer(t, peerModeMissingManifest)
	host, port := empty.hostPort(t)
	good := newPeerServer(t, peerModeHealthy)
	goodHost, goodPort := good.hostPort(t)

	f.addPeer(t, "peer-empty", host, port, true, 1, 1, "")
	f.addPeer(t, "peer-good", goodHost, goodPort, true, 140, 75, "")

	result := f.puller.PullImage(context.Background(), testImage)
	if !result.Succeeded {
		t.Fatalf("pull failed: %+v", result)
	}
	if len(result.Attempts) != 2 {
		t.Fatalf("attempts = %d, want 2", len(result.Attempts))
	}
	if result.Attempts[0].Succeeded {
		t.Error("a peer with no manifest was accepted")
	}
}

// Test 5: no eligible peers at all.
func TestPullWithNoImageHoldersFallsBackToRegistry(t *testing.T) {
	f := newPullerFixture(t)

	peer := newPeerServer(t, peerModeHealthy)
	host, port := peer.hostPort(t)
	f.addPeer(t, "peer-without-image", host, port, false, 1, 1, "")

	result := f.puller.PullImage(context.Background(), testImage)

	if result.Succeeded {
		t.Fatalf("a peer was invented for an image nobody holds: %+v", result)
	}
	if !result.RegistryFallback {
		t.Error("RegistryFallback = false, want true")
	}
	if result.Source != "registry" {
		t.Errorf("source = %q, want registry", result.Source)
	}
	if result.CandidateCount != 0 {
		t.Errorf("candidate_count = %d, want 0", result.CandidateCount)
	}
	if len(result.Attempts) != 0 {
		t.Errorf("attempts = %d, want 0", len(result.Attempts))
	}
	if len(peer.requestedManifestPaths()) != 0 {
		t.Error("a peer that does not hold the image was contacted")
	}
	if result.Reason == "" {
		t.Error("no reason was given for the fallback")
	}
}

// A holder that is unhealthy must not be fetched from.
func TestPullSkipsUnhealthyHolders(t *testing.T) {
	f := newPullerFixture(t)

	unhealthy := newPeerServer(t, peerModeHealthy)
	host, port := unhealthy.hostPort(t)
	f.addPeer(t, "peer-unhealthy", host, port, true, 1, 1, models.HealthUnhealthy)

	result := f.puller.PullImage(context.Background(), testImage)

	if result.Succeeded {
		t.Fatalf("an image was pulled from an unhealthy peer: %+v", result)
	}
	if !result.RegistryFallback {
		t.Error("RegistryFallback = false, want true")
	}
	if result.CandidateCount != 0 {
		t.Errorf("candidate_count = %d, want 0", result.CandidateCount)
	}
	if len(unhealthy.requestedManifestPaths()) != 0 {
		t.Error("an unhealthy peer was contacted")
	}
}

// Test 6: every peer fails.
func TestPullWithAllPeersFailingFallsBackToRegistry(t *testing.T) {
	f := newPullerFixture(t)

	modes := []int32{peerModeMissingManifest, peerModeWrongManifest, peerModeCorruptLayer}
	for i, mode := range modes {
		peer := newPeerServer(t, mode)
		host, port := peer.hostPort(t)
		f.addPeer(t, fmt.Sprintf("peer-%d", i), host, port, true,
			float64(10*(i+1)), float64(5*i), "")
	}

	result := f.puller.PullImage(context.Background(), testImage)

	if result.Succeeded {
		t.Fatalf("the pull reported success although every peer failed: %+v", result)
	}
	if !result.RegistryFallback {
		t.Error("RegistryFallback = false, want true")
	}
	if result.Source != "registry" {
		t.Errorf("source = %q, want registry", result.Source)
	}
	if len(result.Attempts) != 3 {
		t.Fatalf("attempts = %d, want 3: every candidate must be tried: %+v",
			len(result.Attempts), result.Attempts)
	}
	for _, attempt := range result.Attempts {
		if attempt.Succeeded {
			t.Errorf("peer %s reported success", attempt.PeerID)
		}
	}
	// Attempt order must follow the engine's ascending score.
	for i := 1; i < len(result.Attempts); i++ {
		if result.Attempts[i].Score < result.Attempts[i-1].Score {
			t.Errorf("attempt order is not ascending by score: %v then %v",
				result.Attempts[i-1].Score, result.Attempts[i].Score)
		}
	}
	if _, err := f.store.ResolveDescriptor("wayfinder/fixture", "v1"); err == nil {
		t.Error("a failed pull left a tag in the content store")
	}
}

// Test 7: an already-present, verified blob is not downloaded again.
func TestPullSkipsAlreadyVerifiedBlobs(t *testing.T) {
	f := newPullerFixture(t)

	if err := f.image.WriteTo(f.store); err != nil {
		t.Fatalf("seed the local store: %v", err)
	}

	peer := newPeerServer(t, peerModeHealthy)
	host, port := peer.hostPort(t)
	f.addPeer(t, "peer-cached", host, port, true, 2, 2, "")

	result := f.puller.PullImage(context.Background(), testImage)

	if !result.Succeeded {
		t.Fatalf("pull failed: %+v", result)
	}
	attempt := result.Attempts[0]
	if attempt.BlobsFetched != 0 {
		t.Errorf("blobs_fetched = %d, want 0: the blobs were already present", attempt.BlobsFetched)
	}
	if attempt.BlobsReused != 2 {
		t.Errorf("blobs_reused = %d, want 2 (config plus one layer)", attempt.BlobsReused)
	}
	if attempt.BytesFetched != 0 {
		t.Errorf("bytes_fetched = %d, want 0", attempt.BytesFetched)
	}
	if len(peer.requestedManifestPaths()) == 0 {
		t.Error("the manifest was never requested, so the digest could not be resolved")
	}
}

// A blob that is present but corrupt is not trusted.
func TestPullDoesNotTrustCorruptedLocalBlob(t *testing.T) {
	f := newPullerFixture(t)

	if err := f.image.WriteTo(f.store); err != nil {
		t.Fatalf("seed the local store: %v", err)
	}
	corruptLocalBlob(t, f.store, f.image.Layers[0].Digest, []byte("corrupted on disk"))

	peer := newPeerServer(t, peerModeHealthy)
	host, port := peer.hostPort(t)
	f.addPeer(t, "peer-source", host, port, true, 2, 2, "")

	result := f.puller.PullImage(context.Background(), testImage)

	if result.Succeeded {
		t.Fatalf("corrupt local content was accepted: %+v", result)
	}
	if !result.RegistryFallback {
		t.Error("RegistryFallback = false, want true")
	}
	if len(result.Attempts) == 0 {
		t.Fatal("no attempt was made")
	}
	if result.Attempts[0].ErrorKind != "verification" {
		t.Errorf("error kind = %q, want verification", result.Attempts[0].ErrorKind)
	}
}

// Test 8: the fetch is pinned to the advertised digest, not the tag.
func TestPullIsPinnedToTheAdvertisedDigest(t *testing.T) {
	f := newPullerFixture(t)

	peer := newPeerServer(t, peerModeHealthy)
	host, port := peer.hostPort(t)
	f.addPeer(t, "peer-pinned", host, port, true, 2, 2, "")

	result := f.puller.PullImage(context.Background(), testImage)
	if !result.Succeeded {
		t.Fatalf("pull failed: %+v", result)
	}

	paths := peer.requestedManifestPaths()
	if len(paths) == 0 {
		t.Fatal("the manifest was never requested")
	}
	digestForm := f.image.Manifest.Digest.String()
	sawDigest := false
	for _, path := range paths {
		if strings.HasSuffix(path, "/"+digestForm) {
			sawDigest = true
		}
		if strings.HasSuffix(path, "/v1") {
			t.Errorf("the manifest was fetched by tag (%s); it must be pinned to the digest", path)
		}
	}
	if !sawDigest {
		t.Errorf("no request used the manifest digest %s; paths were %v", digestForm, paths)
	}
}

// A peer that serves a substituted manifest cannot satisfy the pinned digest.
func TestPullRejectsSubstitutedManifestUnderTheSameTag(t *testing.T) {
	f := newPullerFixture(t)

	liar := newPeerServer(t, peerModeWrongManifest)
	host, port := liar.hostPort(t)
	f.addPeer(t, "peer-substituter", host, port, true, 2, 2, "")

	result := f.puller.PullImage(context.Background(), testImage)

	if result.Succeeded {
		t.Fatalf("a substituted manifest was accepted: %+v", result)
	}
	if len(result.Attempts) == 0 {
		t.Fatal("no attempt was made")
	}
	if result.Attempts[0].ErrorKind != "verification" {
		t.Errorf("error kind = %q, want verification", result.Attempts[0].ErrorKind)
	}
	if _, err := f.store.ResolveDescriptor("wayfinder/fixture", "v1"); err == nil {
		t.Error("a substituted manifest was tagged in the local store")
	}
}

func TestPullRejectsInvalidInput(t *testing.T) {
	f := newPullerFixture(t)

	result := f.puller.PullImage(context.Background(), "  ")
	if result.Succeeded || !result.RegistryFallback {
		t.Error("a blank reference must produce a registry fallback")
	}
	if result.Reason == "" {
		t.Error("no reason was given for a blank reference")
	}

	result = f.puller.PullImage(context.Background(), "not a reference")
	if result.Succeeded || !result.RegistryFallback {
		t.Error("a malformed reference must produce a registry fallback")
	}
	if result.Reason == "" {
		t.Error("no reason was given for a malformed reference")
	}
}

func TestNewImagePullerRejectsMissingDependencies(t *testing.T) {
	store, err := content.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("content.NewStore() error = %v", err)
	}
	imp, err := importer.New(store, importer.Options{})
	if err != nil {
		t.Fatalf("importer.New() error = %v", err)
	}
	engine := scoring.NewEngine(config.DefaultConfig().Scoring)
	table := NewPeerTable()

	if _, err := NewImagePuller(nil, engine, imp, nil, 0, nil); err == nil {
		t.Error("NewImagePuller(nil table) was accepted")
	}
	if _, err := NewImagePuller(table, nil, imp, nil, 0, nil); err == nil {
		t.Error("NewImagePuller(nil engine) was accepted")
	}
	if _, err := NewImagePuller(table, engine, nil, nil, 0, nil); err == nil {
		t.Error("NewImagePuller(nil importer) was accepted")
	}
}

// The puller is shared by the HTTP handler and the sync loop, so it must be safe
// to use concurrently.
func TestConcurrentPullsAreSafe(t *testing.T) {
	f := newPullerFixture(t)

	peer := newPeerServer(t, peerModeHealthy)
	host, port := peer.hostPort(t)
	f.addPeer(t, "peer-a", host, port, true, 2, 2, "")

	const workers = 6
	results := make(chan bool, workers)
	for i := 0; i < workers; i++ {
		go func() {
			results <- f.puller.PullImage(context.Background(), testImage).Succeeded
		}()
	}
	for i := 0; i < workers; i++ {
		if !<-results {
			t.Fatal("a concurrent pull failed")
		}
	}
	f.assertVerifiedImage(t)
}
