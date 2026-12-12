package agent

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"wayfinder/internal/k8s"
	"wayfinder/internal/oci"
	"wayfinder/internal/oci/images"
)

const fixtureReference = "wayfinder/fixture:v1"

var fixtureDigest = oci.MustParseDigest(
	"sha256:849c9a140a4d04588049947f4e73dc052cc41947f5cdc3c47eed6ba6fbf65c8b")

// completeRecord is a fully available image advertisement.
func completeRecord(reference string) images.Record {
	return images.Record{
		Reference:    reference,
		Repository:   "wayfinder/fixture",
		Tag:          "v1",
		Digest:       fixtureDigest.String(),
		MediaType:    oci.MediaTypeOCIManifest,
		SizeBytes:    532,
		ConfigDigest: "sha256:d8cd5c81437a88e85348809598d8712db91fda707b8f4f91a423faf039149de5",
		LayerDigests: []string{"sha256:122d429ceb55936263de9de57e01697c8df355a7c8ee23792c3c2549fda7ec14"},
		Complete:     true,
	}
}

// imagesTestServer serves an /images advertisement built by the supplied
// function, so a test can control exactly what a peer claims.
func imagesTestServer(t *testing.T, node string, build func() ImagesResponse) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/images", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, http.StatusOK, build())
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

func discoveredPeerFrom(t *testing.T, server *httptest.Server, nodeName string) k8s.DiscoveredPeer {
	t.Helper()
	host, portText, err := net.SplitHostPort(server.Listener.Addr().String())
	if err != nil {
		t.Fatalf("cannot split listener address: %v", err)
	}
	port, err := strconv.Atoi(portText)
	if err != nil {
		t.Fatalf("cannot parse listener port %q: %v", portText, err)
	}
	return k8s.DiscoveredPeer{
		NodeName: nodeName,
		PodName:  "wayfinder-agent-" + nodeName,
		PodIP:    host,
		Port:     port,
	}
}

// TestPeerImageDiscoveryRecordsAvailability covers required agent case 4.
func TestPeerImageDiscoveryRecordsAvailability(t *testing.T) {
	table := NewPeerTable()
	syncer := NewSyncer(nil, table, 0)

	// A peer that has imported the image.
	holder := imagesTestServer(t, "node-a", func() ImagesResponse {
		return ImagesResponse{
			Node:       "node-a",
			ImageCount: 1,
			Images:     []images.Record{completeRecord(fixtureReference)},
			Complete:   true,
		}
	})
	// A peer that has not.
	nonHolder := imagesTestServer(t, "node-c", func() ImagesResponse {
		return ImagesResponse{Node: "node-c", Images: []images.Record{}, Complete: true}
	})

	if err := syncer.PollPeerImages(context.Background(), discoveredPeerFrom(t, holder, "node-a")); err != nil {
		t.Fatalf("PollPeerImages(holder) error = %v", err)
	}
	if err := syncer.PollPeerImages(context.Background(), discoveredPeerFrom(t, nonHolder, "node-c")); err != nil {
		t.Fatalf("PollPeerImages(non-holder) error = %v", err)
	}

	// The peer table now answers the question directly.
	if !table.HasContentImage("node-a", fixtureReference) {
		t.Error("HasContentImage(node-a) = false, want true")
	}
	if table.HasContentImage("node-c", fixtureReference) {
		t.Error("HasContentImage(node-c) = true, want false")
	}
	// A peer that was never polled must not look like it holds the image.
	if table.HasContentImage("node-unknown", fixtureReference) {
		t.Error("HasContentImage for an unknown peer = true, want false")
	}

	claims := table.PeersWithContentImage(fixtureReference)
	if len(claims) != 1 {
		t.Fatalf("PeersWithContentImage() = %d claims, want 1: %+v", len(claims), claims)
	}
	claim := claims[0]
	if claim.NodeName != "node-a" {
		t.Errorf("claim node = %q, want node-a", claim.NodeName)
	}
	if claim.Digest != fixtureDigest.String() {
		t.Errorf("claim digest = %q, want %q", claim.Digest, fixtureDigest)
	}
	if claim.PodIP == "" {
		t.Error("claim has no pod IP, so it could not be contacted later")
	}
	if claim.LastSyncedAt.IsZero() {
		t.Error("claim has no sync timestamp")
	}
}

// TestPeerImageDiscoveryMatchesByDigest covers a digest-pinned request matching
// without the caller knowing the tag.
func TestPeerImageDiscoveryMatchesByDigest(t *testing.T) {
	table := NewPeerTable()
	syncer := NewSyncer(nil, table, 0)

	holder := imagesTestServer(t, "node-a", func() ImagesResponse {
		return ImagesResponse{
			Node: "node-a", ImageCount: 1,
			Images: []images.Record{completeRecord(fixtureReference)}, Complete: true,
		}
	})
	if err := syncer.PollPeerImages(context.Background(), discoveredPeerFrom(t, holder, "node-a")); err != nil {
		t.Fatalf("PollPeerImages() error = %v", err)
	}

	if !table.HasContentImage("node-a", fixtureDigest.String()) {
		t.Error("a digest-pinned lookup failed although the peer advertised that digest")
	}
	claims := table.PeersWithContentImage(fixtureDigest.String())
	if len(claims) != 1 {
		t.Fatalf("PeersWithContentImage(digest) = %d claims, want 1", len(claims))
	}
}

// TestPeerWithoutContentStoreIsNotAdvertisedAsHavingImages covers a peer that
// runs without a content store: its kubelet inventory must not be mistaken for
// verified Wayfinder content.
func TestPeerWithoutContentStoreIsNotAdvertisedAsHavingImages(t *testing.T) {
	table := NewPeerTable()
	syncer := NewSyncer(nil, table, 0)

	// complete=false with a populated list is the contradictory case a buggy or
	// older peer could send. It must not be believed.
	peer := imagesTestServer(t, "node-b", func() ImagesResponse {
		return ImagesResponse{
			Node: "node-b", ImageCount: 1,
			Images:   []images.Record{completeRecord(fixtureReference)},
			Complete: false,
			Notice:   "no content store",
		}
	})
	if err := syncer.PollPeerImages(context.Background(), discoveredPeerFrom(t, peer, "node-b")); err != nil {
		t.Fatalf("PollPeerImages() error = %v", err)
	}
	if table.HasContentImage("node-b", fixtureReference) {
		t.Error("a peer reporting complete=false was believed to hold the image")
	}
}

// TestPeerWithoutImagesEndpointIsTolerated covers a mixed-version cluster where
// an older agent has no /images route.
func TestPeerWithoutImagesEndpointIsTolerated(t *testing.T) {
	table := NewPeerTable()
	syncer := NewSyncer(nil, table, 0)

	legacy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	}))
	defer legacy.Close()

	if err := syncer.PollPeerImages(context.Background(), discoveredPeerFrom(t, legacy, "node-legacy")); err != nil {
		t.Fatalf("PollPeerImages() against a 404 peer error = %v, want nil", err)
	}
	if table.HasContentImage("node-legacy", fixtureReference) {
		t.Error("a peer with no /images endpoint was recorded as holding the image")
	}
	// The peer is known, just empty, so a later stage does not treat it as
	// merely unpolled.
	for _, peer := range table.GetAllPeers() {
		if peer.NodeName == "node-legacy" && !peer.ContentImagesKnown {
			t.Error("ContentImagesKnown = false, want true for a 404 peer")
		}
	}
}

// TestPeerIncompleteAdvertisementIsFiltered proves an incomplete record is not
// recorded even when the peer sends it.
func TestPeerIncompleteAdvertisementIsFiltered(t *testing.T) {
	table := NewPeerTable()
	syncer := NewSyncer(nil, table, 0)

	incomplete := completeRecord(fixtureReference)
	incomplete.Complete = false
	peer := imagesTestServer(t, "node-a", func() ImagesResponse {
		return ImagesResponse{Node: "node-a", ImageCount: 1, Images: []images.Record{incomplete}, Complete: true}
	})
	if err := syncer.PollPeerImages(context.Background(), discoveredPeerFrom(t, peer, "node-a")); err != nil {
		t.Fatalf("PollPeerImages() error = %v", err)
	}
	if table.HasContentImage("node-a", fixtureReference) {
		t.Error("an incomplete advertisement was recorded as available")
	}
}

// TestPeerAdvertisementIsReplacedWholesale covers the stale-claim case: a peer
// that stops holding the image must stop being a candidate.
func TestPeerAdvertisementIsReplacedWholesale(t *testing.T) {
	table := NewPeerTable()
	syncer := NewSyncer(nil, table, 0)

	holder := imagesTestServer(t, "node-a", func() ImagesResponse {
		return ImagesResponse{
			Node: "node-a", ImageCount: 1,
			Images: []images.Record{completeRecord(fixtureReference)}, Complete: true,
		}
	})
	peer := discoveredPeerFrom(t, holder, "node-a")
	if err := syncer.PollPeerImages(context.Background(), peer); err != nil {
		t.Fatalf("first PollPeerImages() error = %v", err)
	}
	if !table.HasContentImage("node-a", fixtureReference) {
		t.Fatal("HasContentImage() is false after the first poll")
	}

	// The peer restarts with an empty store.
	emptied := imagesTestServer(t, "node-a", func() ImagesResponse {
		return ImagesResponse{Node: "node-a", Images: []images.Record{}, Complete: true}
	})
	if err := syncer.PollPeerImages(context.Background(), discoveredPeerFrom(t, emptied, "node-a")); err != nil {
		t.Fatalf("second PollPeerImages() error = %v", err)
	}
	if table.HasContentImage("node-a", fixtureReference) {
		t.Error("the stale advertisement survived a second empty poll")
	}
}

// TestPeerAdvertisementIdentityMismatchIsRejected proves a peer cannot answer
// for a different node.
func TestPeerAdvertisementIdentityMismatchIsRejected(t *testing.T) {
	table := NewPeerTable()
	syncer := NewSyncer(nil, table, 0)

	impostor := imagesTestServer(t, "node-a", func() ImagesResponse {
		return ImagesResponse{
			Node: "some-other-node", ImageCount: 1,
			Images: []images.Record{completeRecord(fixtureReference)}, Complete: true,
		}
	})
	err := syncer.PollPeerImages(context.Background(), discoveredPeerFrom(t, impostor, "node-a"))
	if err == nil {
		t.Fatal("PollPeerImages() accepted an advertisement for a different node")
	}
	if table.HasContentImage("node-a", fixtureReference) {
		t.Error("a mismatched advertisement was recorded")
	}
}

// TestPeerImagePollFailureDoesNotMarkPeerUnhealthy proves an advisory endpoint
// cannot damage telemetry-based health.
func TestPeerImagePollFailureDoesNotMarkPeerUnhealthy(t *testing.T) {
	table := NewPeerTable()
	syncer := NewSyncer(nil, table, 0)

	broken := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer broken.Close()

	table.RegisterDiscovered(k8s.DiscoveredPeer{NodeName: "node-a", PodIP: "10.0.0.1", Port: 8080, Ready: true})
	if err := syncer.PollPeerImages(context.Background(), discoveredPeerFrom(t, broken, "node-a")); err == nil {
		t.Fatal("PollPeerImages() ignored a 500")
	}
	for _, peer := range table.GetAllPeers() {
		if peer.ConsecutiveFailures != 0 {
			t.Errorf("node-a has %d consecutive failures; an image poll must not affect health",
				peer.ConsecutiveFailures)
		}
	}
}

// TestClearContentImages covers losing knowledge of a peer's contents.
func TestClearContentImages(t *testing.T) {
	table := NewPeerTable()
	table.RegisterDiscovered(k8s.DiscoveredPeer{NodeName: "node-a", PodIP: "10.0.0.1", Port: 8080, Ready: true})
	table.RecordContentImages("node-a", "10.0.0.9", 8080, map[string]ContentImage{
		fixtureReference: {Reference: fixtureReference, Digest: fixtureDigest.String()},
	})
	if !table.HasContentImage("node-a", fixtureReference) {
		t.Fatal("HasContentImage() is false after recording")
	}
	table.ClearContentImages("node-a")
	if table.HasContentImage("node-a", fixtureReference) {
		t.Error("HasContentImage() is true after clearing")
	}
	// Clearing an unknown peer must not panic.
	table.ClearContentImages("node-nonexistent")
	table.RecordContentImages("", "", 0, nil)
}

// TestContentImagesAreCopiedNotShared covers the aliasing hazard: a caller
// mutating what it passed in, or what it got back, must not corrupt the table.
func TestContentImagesAreCopiedNotShared(t *testing.T) {
	table := NewPeerTable()
	table.RegisterDiscovered(k8s.DiscoveredPeer{NodeName: "node-a", PodIP: "10.0.0.1", Port: 8080, Ready: true})

	source := map[string]ContentImage{
		fixtureReference: {Reference: fixtureReference, Digest: fixtureDigest.String(), LayerDigests: []string{"a"}},
	}
	table.RecordContentImages("node-a", "10.0.0.1", 8080, source)

	// Mutating the caller's map must not affect the table.
	delete(source, fixtureReference)
	if !table.HasContentImage("node-a", fixtureReference) {
		t.Error("mutating the caller's map changed the table")
	}

	// Mutating a returned copy must not affect the table either.
	returned := table.ContentImagesFor("node-a")
	delete(returned, fixtureReference)
	returned[fixtureReference] = ContentImage{Reference: "other"}
	if !table.HasContentImage("node-a", fixtureReference) {
		t.Error("mutating a returned map changed the table")
	}

	// The same applies to the snapshot copy.
	for _, peer := range table.GetAllPeers() {
		if peer.NodeName != "node-a" {
			continue
		}
		delete(peer.ContentImages, fixtureReference)
	}
	if !table.HasContentImage("node-a", fixtureReference) {
		t.Error("mutating a snapshot copy changed the table")
	}
}

// TestPeerTableContentImagesAreConcurrencySafe exercises concurrent polls and
// reads, which is what the sync loop does.
func TestPeerTableContentImagesAreConcurrencySafe(t *testing.T) {
	table := NewPeerTable()
	syncer := NewSyncer(nil, table, 0)
	syncer.SetMetrics(nil)

	peer := imagesTestServer(t, "node-a", func() ImagesResponse {
		return ImagesResponse{
			Node: "node-a", ImageCount: 1,
			Images: []images.Record{completeRecord(fixtureReference)}, Complete: true,
		}
	})
	discovered := discoveredPeerFrom(t, peer, "node-a")
	table.RegisterDiscovered(k8s.DiscoveredPeer{
		NodeName: "node-a", PodIP: discovered.PodIP, Port: discovered.Port, Ready: true,
	})

	done := make(chan struct{})
	for i := 0; i < 4; i++ {
		go func() {
			defer func() { done <- struct{}{} }()
			for j := 0; j < 25; j++ {
				_ = syncer.PollPeerImages(context.Background(), discovered)
			}
		}()
	}
	for i := 0; i < 4; i++ {
		go func() {
			defer func() { done <- struct{}{} }()
			for j := 0; j < 25; j++ {
				_ = table.PeersWithContentImage(fixtureReference)
				_ = table.HasContentImage("node-a", fixtureReference)
				_ = table.GetAllPeers()
			}
		}()
	}
	for i := 0; i < 8; i++ {
		<-done
	}
	if !table.HasContentImage("node-a", fixtureReference) {
		t.Error("the image is missing after concurrent polling")
	}
}

// TestPeersResponseIncludesContentImages proves the advertisement is visible in
// the existing /peers endpoint, which is where an operator already looks.
func TestPeersResponseIncludesContentImages(t *testing.T) {
	table := NewPeerTable()
	table.RegisterDiscovered(k8s.DiscoveredPeer{NodeName: "node-a", PodIP: "10.0.0.1", Port: 8080, Ready: true})
	table.RecordContentImages("node-a", "10.0.0.9", 8080, map[string]ContentImage{
		fixtureReference: {Reference: fixtureReference, Digest: fixtureDigest.String()},
	})

	server := NewServer(nil, table, nil, "local-node", 0)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, "/peers", nil))

	var response struct {
		Peers []PeerEntry `json:"peers"`
	}
	if err := json.Unmarshal(recorder.Body.Bytes(), &response); err != nil {
		t.Fatalf("/peers response is not valid JSON: %v", err)
	}
	if len(response.Peers) != 1 {
		t.Fatalf("peers = %d, want 1", len(response.Peers))
	}
	peer := response.Peers[0]
	if !peer.ContentImagesKnown {
		t.Error("content_images_known = false, want true")
	}
	if _, ok := peer.ContentImages[fixtureReference]; !ok {
		t.Errorf("content_images = %v, want it to contain %s", peer.ContentImages, fixtureReference)
	}
	// The kubelet inventory must remain a separate, untouched field.
	if peer.AvailableImages == nil {
		t.Error("available_images is nil; the existing field must stay populated")
	}
}
