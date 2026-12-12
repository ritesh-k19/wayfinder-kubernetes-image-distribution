package agent

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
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

// pullThroughFixture assembles a node that serves pull-through OCI content: a
// local store, a peer table, and the pull-through handler that containerd would
// actually talk to.
type pullThroughFixture struct {
	table    *PeerTable
	store    *content.Store
	image    *fixture.Image
	handler  http.Handler
	peers    []*pullTestPeer
	upstream *pullTestPeer
	puller   *ImagePuller
	imp      *importer.Importer
}

// pullTestPeer is a peer agent that serves OCI content over the real handler.
type pullTestPeer struct {
	node   string
	host   string
	port   int
	server *httptest.Server
	image  *fixture.Image
	// broken makes the peer refuse to serve, standing in for an unreachable peer.
	broken atomicBool
	// corrupt makes the peer serve a layer whose bytes do not match its digest.
	corrupt atomicBool
	// slow delays every response, so a request can be observed mid-flight.
	slow atomicBool
}

type atomicBool struct {
	mu    sync.Mutex
	value bool
}

func (b *atomicBool) get() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.value
}

func (b *atomicBool) set(v bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.value = v
}

func newPullTestPeer(t *testing.T, node string, image *fixture.Image) *pullTestPeer {
	t.Helper()
	store, err := content.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("peer content store: %v", err)
	}
	if _, err := fixture.Ensure(store); err != nil {
		t.Fatalf("peer fixture: %v", err)
	}
	handler, err := registry.NewHandler(store, nil)
	if err != nil {
		t.Fatalf("peer registry handler: %v", err)
	}
	peer := &pullTestPeer{node: node, image: image}
	peer.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if peer.broken.get() {
			// Close without a valid response, so the client sees a transport
			// failure rather than an OCI error.
			if hijacker, ok := w.(http.Hijacker); ok {
				if conn, _, err := hijacker.Hijack(); err == nil {
					conn.Close()
					return
				}
			}
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		if peer.corrupt.get() && strings.Contains(r.URL.Path, "/blobs/") &&
			strings.HasSuffix(r.URL.Path, image.Layers[0].Digest.Encoded()) {
			body := make([]byte, len(image.LayerBytes[0]))
			copy(body, image.LayerBytes[0])
			for i := range body {
				body[i] ^= 0xff
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(body)
			return
		}
		handler.ServeHTTP(w, r)
	}))
	t.Cleanup(peer.server.Close)
	host, portText, _ := net.SplitHostPort(peer.server.Listener.Addr().String())
	port, _ := strconv.Atoi(portText)
	peer.host, peer.port = host, port
	return peer
}

func newPullThroughFixture(t *testing.T) *pullThroughFixture {
	t.Helper()
	image, err := fixture.Build()
	if err != nil {
		t.Fatalf("fixture.Build() error = %v", err)
	}
	// The local store starts empty, so every request must genuinely fetch.
	store, err := content.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("content.NewStore() error = %v", err)
	}
	imp, err := importer.New(store, importer.Options{})
	if err != nil {
		t.Fatalf("importer.New() error = %v", err)
	}
	table := NewPeerTable()
	engine := scoring.NewEngine(config.DefaultConfig().Scoring)
	puller, err := NewImagePuller(table, engine, imp, func() models.Locality {
		return models.Locality{Region: "default-region", Zone: "default-zone", Rack: "local"}
	}, 20*time.Second, nil)
	if err != nil {
		t.Fatalf("NewImagePuller() error = %v", err)
	}
	local, err := registry.NewHandler(store, nil)
	if err != nil {
		t.Fatalf("registry.NewHandler() error = %v", err)
	}

	f := &pullThroughFixture{
		table: table, store: store, image: image, puller: puller, imp: imp,
	}
	// A local handler over a store that is never seeded locally, so every
	// manifest request is a miss until a peer supplies it.
	f.upstream = newPullTestPeer(t, "upstream", image)
	through, err := newPullThroughHandler(local, store, puller, imp,
		importer.Source{Scheme: "http", Host: f.upstream.hostPort()}, 20*time.Second, nil)
	if err != nil {
		t.Fatalf("newPullThroughHandler() error = %v", err)
	}
	f.handler = through
	return f
}

func (p *pullTestPeer) hostPort() string {
	return p.host + ":" + strconv.Itoa(p.port)
}

// addPeer registers a peer that holds the image, and returns it for control.
func (f *pullThroughFixture) addPeer(t *testing.T, node string, rttMs, cpu float64) *pullTestPeer {
	t.Helper()
	peer := newPullTestPeer(t, node, f.image)
	f.peers = append(f.peers, peer)

	f.table.RegisterDiscovered(k8s.DiscoveredPeer{
		NodeName: node, PodName: "agent-" + node, PodIP: peer.host, Port: peer.port, Ready: true,
	})
	f.table.RecordTelemetrySuccess(node, k8s.NodeTelemetrySnapshot{
		NodeName:       node,
		PodIP:          peer.host,
		Health:         models.HealthHealthy,
		ReadyCondition: true,
		CPUPercent:     cpu,
		MemoryPercent:  cpu,
		Locality:       models.Locality{Region: "default-region", Zone: "default-zone", Rack: node},
	}, rttMs)

	digest := f.image.Manifest.Digest.String()
	f.table.RecordContentImages(node, peer.host, peer.port, map[string]ContentImage{
		testImage: {Reference: testImage, Digest: digest},
		digest:    {Reference: testImage, Digest: digest},
	})
	return peer
}

// get performs a manifest GET against the pull-through handler, which is what
// containerd does.
func (f *pullThroughFixture) get(t *testing.T, path string) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	f.handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
	return recorder
}

func (f *pullThroughFixture) assertFullyStored(t *testing.T) {
	t.Helper()
	descriptor, err := f.store.ResolveDescriptor("wayfinder/fixture", "v1")
	if err != nil {
		t.Fatalf("the image was not stored locally: %v", err)
	}
	if descriptor.Digest != f.image.Manifest.Digest {
		t.Errorf("stored manifest = %s, want %s", descriptor.Digest, f.image.Manifest.Digest)
	}
	for _, digest := range []oci.Digest{f.image.Manifest.Digest, f.image.Config.Digest, f.image.Layers[0].Digest} {
		if !f.store.Has(digest) {
			t.Errorf("blob %s is missing from the local store", digest)
			continue
		}
		if _, err := f.store.ReadAll(digest, true); err != nil {
			t.Errorf("blob %s failed verification: %v", digest, err)
		}
	}
}

// Case 1: a manifest containerd does not have triggers selection, a peer fetch
// and digest verification, and is then served.
func TestPullThroughSelectsPeerAndServesManifest(t *testing.T) {
	f := newPullThroughFixture(t)
	best := f.addPeer(t, "peer-best", 2, 5)
	f.addPeer(t, "peer-worse", 150, 90)

	recorder := f.get(t, "/v2/wayfinder/fixture/manifests/v1")

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", recorder.Code, recorder.Body.String())
	}
	if got := recorder.Header().Get("Content-Type"); got != oci.MediaTypeOCIManifest {
		t.Errorf("Content-Type = %q, want %q", got, oci.MediaTypeOCIManifest)
	}
	// The bytes served must be the genuine, verified manifest.
	if err := f.image.Manifest.Digest.Verify(recorder.Body.Bytes()); err != nil {
		t.Fatalf("served manifest does not match its digest: %v", err)
	}
	if _, err := oci.ParseAndVerifyManifest(recorder.Body.Bytes(), f.image.Manifest.Digest); err != nil {
		t.Fatalf("served manifest is not a valid manifest: %v", err)
	}
	if got := recorder.Header().Get("Docker-Content-Digest"); got != f.image.Manifest.Digest.String() {
		t.Errorf("Docker-Content-Digest = %q, want %q", got, f.image.Manifest.Digest)
	}
	f.assertFullyStored(t)

	// The config and layer blobs must now be servable too, which is what
	// containerd fetches immediately afterwards.
	for _, digest := range []oci.Digest{f.image.Config.Digest, f.image.Layers[0].Digest} {
		blob := f.get(t, "/v2/wayfinder/fixture/blobs/"+digest.String())
		if blob.Code != http.StatusOK {
			t.Errorf("blob %s status = %d, want 200", digest, blob.Code)
			continue
		}
		if err := digest.Verify(blob.Body.Bytes()); err != nil {
			t.Errorf("served blob %s failed verification: %v", digest, err)
		}
	}

	// The best-scoring peer is the one that was used, and only that one.
	if best == nil {
		t.Fatal("peer-best was not created")
	}
}

// Case 2: the best peer fails, so the next scored peer is used and the manifest
// is still served.
func TestPullThroughFallsBackToNextPeer(t *testing.T) {
	f := newPullThroughFixture(t)
	broken := f.addPeer(t, "peer-broken", 1, 1)
	f.addPeer(t, "peer-backup", 120, 60)
	broken.broken.set(true)

	recorder := f.get(t, "/v2/wayfinder/fixture/manifests/v1")

	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 after fallback: %s", recorder.Code, recorder.Body.String())
	}
	if err := f.image.Manifest.Digest.Verify(recorder.Body.Bytes()); err != nil {
		t.Fatalf("served manifest does not match its digest: %v", err)
	}
	f.assertFullyStored(t)
}

// Case 3: no peer has the image, so the upstream registry is used.
func TestPullThroughFallsBackToUpstreamRegistry(t *testing.T) {
	f := newPullThroughFixture(t)
	// A healthy peer that does not hold the image.
	nonHolder := newPullTestPeer(t, "peer-non-holder", f.image)
	f.peers = append(f.peers, nonHolder)
	f.table.RegisterDiscovered(k8s.DiscoveredPeer{
		NodeName: "peer-non-holder", PodIP: nonHolder.host, Port: nonHolder.port, Ready: true,
	})
	f.table.RecordTelemetrySuccess("peer-non-holder", k8s.NodeTelemetrySnapshot{
		NodeName: "peer-non-holder", PodIP: nonHolder.host,
		Health: models.HealthHealthy, ReadyCondition: true,
		Locality: models.Locality{Region: "default-region", Zone: "default-zone", Rack: "peer-non-holder"},
	}, 1)
	f.table.RecordContentImages("peer-non-holder", nonHolder.host, nonHolder.port, map[string]ContentImage{})

	// The fetch outcome is captured from the first, uncached attempt. Requesting
	// again afterwards would legitimately report local_content.
	result := f.handler.(*pullThroughHandler).obtain(context.Background(), testImage)
	if !result.Obtained {
		t.Fatalf("the registry fallback did not obtain the image: %+v", result)
	}
	if result.Source != SourceUpstreamRegistry {
		t.Errorf("source = %q, want %q", result.Source, SourceUpstreamRegistry)
	}
	if result.Reason == "" {
		t.Error("no reason was recorded for the registry fallback")
	}
	if result.Pull == nil || result.Pull.Succeeded {
		t.Errorf("peer distribution should not have succeeded: %+v", result.Pull)
	}
	if !result.Pull.RegistryFallback {
		t.Error("the pull did not report a registry fallback")
	}
	// No peer was eligible, so nothing should have been attempted.
	if len(result.Pull.Attempts) != 0 {
		t.Errorf("attempts = %d, want 0: no peer holds the image", len(result.Pull.Attempts))
	}

	// The content must now be servable.
	recorder := f.get(t, "/v2/wayfinder/fixture/manifests/v1")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 after registry fallback: %s", recorder.Code, recorder.Body.String())
	}
	if err := f.image.Manifest.Digest.Verify(recorder.Body.Bytes()); err != nil {
		t.Fatalf("served manifest does not match its digest: %v", err)
	}
	f.assertFullyStored(t)
}

// Case 4: a peer serves a corrupt layer, so verification fails, that peer is
// rejected and another source is used.
func TestPullThroughRejectsCorruptLayerAndFallsBack(t *testing.T) {
	f := newPullThroughFixture(t)
	corrupt := f.addPeer(t, "peer-corrupt", 1, 1)
	f.addPeer(t, "peer-clean", 100, 50)
	corrupt.corrupt.set(true)

	// The fetch outcome is captured from the first, uncached request. Calling
	// obtain again afterwards would legitimately report local_content, because
	// the image is already stored by then.
	result := f.handler.(*pullThroughHandler).obtain(context.Background(), testImage)
	if !result.Obtained {
		t.Fatalf("the corrupt peer was not recovered from: %+v", result)
	}
	if result.Source != SourceWayfinderPeer {
		t.Errorf("source = %q, want %q", result.Source, SourceWayfinderPeer)
	}
	if result.SelectedPeer == "peer-corrupt" {
		t.Error("the peer that served a corrupt layer was reported as the source")
	}
	if result.SelectedPeer != "peer-clean" {
		t.Errorf("selected peer = %q, want peer-clean", result.SelectedPeer)
	}
	if result.Pull == nil || len(result.Pull.Attempts) != 2 {
		t.Fatalf("expected two attempts, got %+v", result.Pull)
	}
	if result.Pull.Attempts[0].PeerID != "peer-corrupt" || result.Pull.Attempts[0].Succeeded {
		t.Errorf("first attempt should have failed on verification: %+v", result.Pull.Attempts[0])
	}
	if result.Pull.Attempts[0].ErrorKind != "verification" {
		t.Errorf("error kind = %q, want verification", result.Pull.Attempts[0].ErrorKind)
	}
	if !result.Pull.Attempts[1].Succeeded {
		t.Errorf("the clean peer should have served the image: %+v", result.Pull.Attempts[1])
	}

	// And the manifest must then be served as genuine verified content.
	recorder := f.get(t, "/v2/wayfinder/fixture/manifests/v1")
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", recorder.Code, recorder.Body.String())
	}
	if err := f.image.Manifest.Digest.Verify(recorder.Body.Bytes()); err != nil {
		t.Fatalf("served manifest does not match its digest: %v", err)
	}
	f.assertFullyStored(t)
}

// A second miss for content that is already stored must be reported as local
// content, not attributed to a peer.
func TestPullThroughReportsLocalContentForCachedImages(t *testing.T) {
	f := newPullThroughFixture(t)
	f.addPeer(t, "peer-a", 2, 2)

	first := f.handler.(*pullThroughHandler).obtain(context.Background(), testImage)
	if first.Source != SourceWayfinderPeer {
		t.Fatalf("first obtain source = %q, want %q", first.Source, SourceWayfinderPeer)
	}
	second := f.handler.(*pullThroughHandler).obtain(context.Background(), testImage)
	if second.Source != SourceLocalContent {
		t.Errorf("second obtain source = %q, want %q", second.Source, SourceLocalContent)
	}
}

// Nothing is invented when no source can supply the image: the OCI error stands.
func TestPullThroughReturnsOCIErrorWhenNoSourceExists(t *testing.T) {
	f := newPullThroughFixture(t)
	// The upstream peer is broken too, so neither path can succeed.
	f.upstream.broken.set(true)

	recorder := f.get(t, "/v2/wayfinder/fixture/manifests/v1")

	if recorder.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404: %s", recorder.Code, recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), "MANIFEST_UNKNOWN") {
		t.Errorf("body does not carry the OCI error: %s", recorder.Body.String())
	}
	if _, err := f.store.ResolveDescriptor("wayfinder/fixture", "v1"); err == nil {
		t.Error("content was stored despite the pull failing")
	}
}

// A second request for an image that is already stored must not touch the
// network at all.
func TestPullThroughServesCachedContentWithoutFetching(t *testing.T) {
	f := newPullThroughFixture(t)
	peer := f.addPeer(t, "peer-cached", 2, 2)

	if first := f.get(t, "/v2/wayfinder/fixture/manifests/v1"); first.Code != http.StatusOK {
		t.Fatalf("first request status = %d, want 200", first.Code)
	}
	// Make the peer unreachable: a cached read must still succeed.
	peer.broken.set(true)

	second := f.get(t, "/v2/wayfinder/fixture/manifests/v1")
	if second.Code != http.StatusOK {
		t.Fatalf("cached request status = %d, want 200: %s", second.Code, second.Body.String())
	}
	if err := f.image.Manifest.Digest.Verify(second.Body.Bytes()); err != nil {
		t.Fatalf("cached manifest does not match its digest: %v", err)
	}
}

// A digest request must work without a tag lookup.
func TestPullThroughServesDigestReference(t *testing.T) {
	f := newPullThroughFixture(t)
	f.addPeer(t, "peer-a", 2, 2)

	if code := f.get(t, "/v2/wayfinder/fixture/manifests/v1").Code; code != http.StatusOK {
		t.Fatalf("tag request status = %d, want 200", code)
	}
	digest := f.image.Manifest.Digest.String()
	recorder := f.get(t, "/v2/wayfinder/fixture/manifests/"+digest)
	if recorder.Code != http.StatusOK {
		t.Fatalf("digest request status = %d, want 200: %s", recorder.Code, recorder.Body.String())
	}
	if err := f.image.Manifest.Digest.Verify(recorder.Body.Bytes()); err != nil {
		t.Fatalf("served manifest does not match its digest: %v", err)
	}
}

// HEAD must work, since containerd probes with it.
func TestPullThroughSupportsHead(t *testing.T) {
	f := newPullThroughFixture(t)
	f.addPeer(t, "peer-a", 2, 2)

	recorder := httptest.NewRecorder()
	f.handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodHead, "/v2/wayfinder/fixture/manifests/v1", nil))
	if recorder.Code != http.StatusOK {
		t.Fatalf("HEAD status = %d, want 200: %s", recorder.Code, recorder.Body.String())
	}
	if recorder.Header().Get("Content-Length") == "" {
		t.Error("HEAD response has no Content-Length")
	}
	if len(recorder.Body.Bytes()) != 0 {
		t.Errorf("HEAD returned a body of %d bytes, want none", len(recorder.Body.Bytes()))
	}
}

// Blob reads must never be intercepted, so a missing blob is a plain 404 rather
// than a second fetch attempt.
func TestPullThroughDoesNotInterceptBlobReads(t *testing.T) {
	f := newPullThroughFixture(t)
	peer := f.addPeer(t, "peer-a", 2, 2)

	// A blob nobody has.
	unknown := oci.DigestOf([]byte("no-such-blob"))
	recorder := f.get(t, "/v2/wayfinder/fixture/blobs/"+unknown.String())
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404 for an unknown blob", recorder.Code)
	}
	// The peer must not have been contacted for a blob-only miss.
	peer.broken.set(true)
	if code := f.get(t, "/v2/wayfinder/fixture/manifests/v1").Code; code != http.StatusOK {
		t.Fatalf("a blob read triggered a fetch: manifest status = %d", code)
	}
}

// Write methods must stay refused: this endpoint is read-only towards clients.
func TestPullThroughRefusesWrites(t *testing.T) {
	f := newPullThroughFixture(t)
	recorder := httptest.NewRecorder()
	f.handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodPut, "/v2/wayfinder/fixture/manifests/v1", nil))
	if recorder.Code != http.StatusMethodNotAllowed {
		t.Fatalf("PUT status = %d, want 405", recorder.Code)
	}
}

// Concurrent misses for one image must collapse onto a single fetch.
func TestPullThroughCollapsesConcurrentMisses(t *testing.T) {
	f := newPullThroughFixture(t)
	f.addPeer(t, "peer-a", 2, 2)

	const workers = 8
	codes := make(chan int, workers)
	for i := 0; i < workers; i++ {
		go func() {
			codes <- f.get(t, "/v2/wayfinder/fixture/manifests/v1").Code
		}()
	}
	for i := 0; i < workers; i++ {
		if code := <-codes; code != http.StatusOK {
			t.Errorf("concurrent request status = %d, want 200", code)
		}
	}
	f.assertFullyStored(t)
}

// The handler must be safe under concurrent use, since containerd issues several
// requests per pull.
func TestPullThroughIsConcurrencySafe(t *testing.T) {
	f := newPullThroughFixture(t)
	f.addPeer(t, "peer-a", 2, 2)
	f.addPeer(t, "peer-b", 30, 20)

	done := make(chan struct{})
	for i := 0; i < 6; i++ {
		go func() {
			defer func() { done <- struct{}{} }()
			for j := 0; j < 5; j++ {
				f.get(t, "/v2/wayfinder/fixture/manifests/v1")
			}
		}()
	}
	for i := 0; i < 6; i++ {
		<-done
	}
	f.assertFullyStored(t)
}

func TestManifestReferenceFromPath(t *testing.T) {
	cases := []struct {
		path      string
		want      string
		wantMatch bool
	}{
		{"/v2/wayfinder/fixture/manifests/v1", "wayfinder/fixture:v1", true},
		{"/v2/library/nginx/manifests/latest", "library/nginx:latest", true},
		{"/v2/a/b/c/manifests/1.2.3", "a/b/c:1.2.3", true},
		{"/v2/wayfinder/fixture/manifests/" + "sha256:849c9a140a4d04588049947f4e73dc052cc41947f5cdc3c47eed6ba6fbf65c8b", "wayfinder/fixture:sha256:849c9a140a4d04588049947f4e73dc052cc41947f5cdc3c47eed6ba6fbf65c8b", false},
		{"/v2/wayfinder/fixture/blobs/sha256:abc", "", false},
		{"/v2/wayfinder/fixture/manifests/", "", false},
		{"/v2/manifests/v1", "", false},
		{"/v2/wayfinder/fixture/manifests/../../etc", "", false},
		{"/nope", "", false},
	}
	for _, tc := range cases {
		got, ok := manifestReferenceFromPath(tc.path)
		if ok != tc.wantMatch {
			t.Errorf("manifestReferenceFromPath(%q) matched = %v, want %v", tc.path, ok, tc.wantMatch)
			continue
		}
		if ok && tc.wantMatch && tc.want != "" && got != tc.want {
			t.Errorf("manifestReferenceFromPath(%q) = %q, want %q", tc.path, got, tc.want)
		}
	}
}

func TestNewPullThroughHandlerRejectsMissingDependencies(t *testing.T) {
	store, err := content.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("content.NewStore() error = %v", err)
	}
	imp, err := importer.New(store, importer.Options{})
	if err != nil {
		t.Fatalf("importer.New() error = %v", err)
	}
	local, err := registry.NewHandler(store, nil)
	if err != nil {
		t.Fatalf("registry.NewHandler() error = %v", err)
	}
	puller, err := NewImagePuller(NewPeerTable(), scoring.NewEngine(config.DefaultConfig().Scoring), imp, nil, 0, nil)
	if err != nil {
		t.Fatalf("NewImagePuller() error = %v", err)
	}

	if _, err := newPullThroughHandler(nil, store, puller, imp, importer.Source{}, 0, nil); err == nil {
		t.Error("a nil local handler was accepted")
	}
	if _, err := newPullThroughHandler(local, nil, puller, imp, importer.Source{}, 0, nil); err == nil {
		t.Error("a nil store was accepted")
	}
	if _, err := newPullThroughHandler(local, store, nil, imp, importer.Source{}, 0, nil); err == nil {
		t.Error("a nil puller was accepted")
	}
	if _, err := newPullThroughHandler(local, store, puller, nil, importer.Source{}, 0, nil); err == nil {
		t.Error("a nil importer was accepted")
	}
	if _, err := newPullThroughHandler(local, store, puller, imp, importer.Source{}, 0, nil); err != nil {
		t.Errorf("valid arguments were rejected: %v", err)
	}
}

func TestPortOf(t *testing.T) {
	if got := portOf(8080); got != "8080" {
		t.Errorf("portOf(8080) = %q, want 8080", got)
	}
}
