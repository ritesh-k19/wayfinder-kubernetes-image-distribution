package agent

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"wayfinder/internal/config"
	"wayfinder/internal/oci"
	"wayfinder/internal/oci/content"
	"wayfinder/internal/oci/fixture"
	"wayfinder/internal/oci/images"
	"wayfinder/internal/oci/importer"
	"wayfinder/internal/scoring"
)

// upstreamRegistry is a minimal HTTP registry that serves the deterministic
// fixture, standing in for the real Wayfinder registry so the agent tests do not
// need a network.
func upstreamRegistry(t *testing.T) *httptest.Server {
	t.Helper()
	image, err := fixture.Build()
	if err != nil {
		t.Fatalf("fixture.Build() error = %v", err)
	}
	handler := http.NewServeMux()
	handler.HandleFunc("/v2/", func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		// Only the fixture repository exists here, so an unknown repository must
		// 404 the way a real registry would.
		if !strings.HasPrefix(path, "/v2/wayfinder/fixture/") {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		switch {
		case strings.Contains(path, "/manifests/"):
			w.Header().Set("Docker-Content-Digest", image.Manifest.Digest.String())
			w.Header().Set("Content-Type", oci.MediaTypeOCIManifest)
			_, _ = w.Write(image.ManifestBytes)
		case strings.Contains(path, "/blobs/"):
			reference := path[strings.LastIndex(path, "/")+1:]
			digest := oci.Digest(reference)
			var body []byte
			switch {
			case digest == image.Config.Digest:
				body = image.ConfigBytes
			case digest == image.Layers[0].Digest:
				body = image.LayerBytes[0]
			default:
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write(body)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return server
}

// newImageServer builds an agent server with a content store wired in, and
// returns it plus the store and the upstream source.
func newImageServer(t *testing.T, nodeName string) (*Server, *content.Store, importer.Source) {
	t.Helper()
	store, err := content.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("content.NewStore() error = %v", err)
	}
	catalog, err := images.NewCatalog(store)
	if err != nil {
		t.Fatalf("images.NewCatalog() error = %v", err)
	}
	imp, err := importer.New(store, importer.Options{})
	if err != nil {
		t.Fatalf("importer.New() error = %v", err)
	}
	upstream := upstreamRegistry(t)
	source := importer.Source{Scheme: "http", Host: strings.TrimPrefix(upstream.URL, "http://")}

	server := NewServer(nil, NewPeerTable(), scoring.NewEngine(config.DefaultConfig().Scoring), nodeName, 0)
	server.SetImageService(catalog, imp, source)
	return server, store, source
}

func getJSON(t *testing.T, server *Server, path string, out any) *http.Response {
	t.Helper()
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, path, nil))
	if out != nil {
		if err := json.Unmarshal(recorder.Body.Bytes(), out); err != nil {
			t.Fatalf("GET %s: response is not valid JSON: %v (body %q)", path, err, recorder.Body.String())
		}
	}
	return recorder.Result()
}

func postJSON(t *testing.T, server *Server, path string, body any) *http.Response {
	t.Helper()
	encoded, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal request: %v", err)
	}
	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, path, strings.NewReader(string(encoded)))
	server.Handler().ServeHTTP(recorder, request)
	return recorder.Result()
}

// TestImagesEndpointEmptyList covers required agent case 2: an agent with a
// content store that holds nothing advertises an empty list, not an error.
func TestImagesEndpointEmptyList(t *testing.T) {
	server, _, _ := newImageServer(t, "node-a")

	var response ImagesResponse
	result := getJSON(t, server, "/images", &response)
	if result.StatusCode != http.StatusOK {
		t.Fatalf("GET /images status = %d, want 200", result.StatusCode)
	}
	if !response.Complete {
		t.Error("complete = false, want true for an agent that has a content store")
	}
	if response.ImageCount != 0 {
		t.Errorf("image_count = %d, want 0", response.ImageCount)
	}
	if response.Images == nil {
		t.Error("images = null, want an empty array so JSON consumers get a list")
	}
	if len(response.Images) != 0 {
		t.Errorf("images = %v, want empty", response.Images)
	}
	if response.Node != "node-a" {
		t.Errorf("node = %q, want node-a", response.Node)
	}
	if response.GeneratedAt.IsZero() {
		t.Error("generated_at is missing")
	}
}

// TestImagesEndpointWithoutContentStoreIsIncomplete proves an agent with no
// store never passes anything off as verified content.
func TestImagesEndpointWithoutContentStoreIsIncomplete(t *testing.T) {
	server := NewServer(nil, NewPeerTable(), scoring.NewEngine(config.DefaultConfig().Scoring), "node-b", 0)

	var response ImagesResponse
	result := getJSON(t, server, "/images", &response)
	if result.StatusCode != http.StatusOK {
		t.Fatalf("GET /images status = %d, want 200", result.StatusCode)
	}
	if response.Complete {
		t.Error("complete = true for an agent with no content store")
	}
	if len(response.Images) != 0 {
		t.Errorf("images = %v, want empty", response.Images)
	}
	if response.Notice == "" {
		t.Error("notice is empty, so a consumer cannot tell why the list is empty")
	}
}

// TestImportThenAdvertise covers required agent cases 1, 3 and 5 end to end:
// import an image, see it advertised, and see a peer without it advertised as
// not having it.
func TestImportThenAdvertise(t *testing.T) {
	server, store, _ := newImageServer(t, "node-a")

	// Before the import nothing is advertised.
	var before ImagesResponse
	getJSON(t, server, "/images", &before)
	if before.ImageCount != 0 {
		t.Fatalf("image_count before import = %d, want 0", before.ImageCount)
	}

	result := postJSON(t, server, "/images", ImportImageRequest{Reference: "wayfinder/fixture:v1"})
	if result.StatusCode != http.StatusOK {
		t.Fatalf("POST /images status = %d, want 200 (body %q)", result.StatusCode, readAll(t, result))
	}
	var imported ImportImageResponse
	decodeJSON(t, result, &imported)
	if !imported.NowAvailable {
		t.Error("now_available = false immediately after a successful import")
	}
	if imported.BlobsFetched != 2 {
		t.Errorf("blobs_fetched = %d, want 2 (config plus one layer)", imported.BlobsFetched)
	}
	if imported.BytesFetched == 0 {
		t.Error("bytes_fetched = 0, want the manifest plus blobs")
	}
	if imported.Digest == "" {
		t.Error("digest is empty in the import response")
	}

	// The content really is in the store and verified.
	descriptor, err := store.ResolveDescriptor("wayfinder/fixture", "v1")
	if err != nil {
		t.Fatalf("ResolveDescriptor() after import = %v", err)
	}
	if descriptor.Digest.String() != imported.Digest {
		t.Errorf("stored digest = %s, import response said %s", descriptor.Digest, imported.Digest)
	}
	if _, err := store.ReadAll(descriptor.Digest, true); err != nil {
		t.Errorf("stored manifest failed verification: %v", err)
	}

	// It is now advertised.
	var after ImagesResponse
	getJSON(t, server, "/images", &after)
	if after.ImageCount != 1 {
		t.Fatalf("image_count after import = %d, want 1", after.ImageCount)
	}
	record := after.Images[0]
	if record.Reference != "wayfinder/fixture:v1" {
		t.Errorf("advertised reference = %q", record.Reference)
	}
	if record.Digest != imported.Digest {
		t.Errorf("advertised digest = %q, import said %q", record.Digest, imported.Digest)
	}
	if !record.Complete {
		t.Error("advertised record is not complete")
	}
	if record.ConfigDigest == "" || len(record.LayerDigests) == 0 {
		t.Error("advertised record is missing the digests a peer would need to check the claim")
	}
}

// TestAdvertisementIsNotDerivedFromATagAlone covers required agent case 5 and
// the "do not advertise merely because a tag exists" rule: after a blob is
// removed behind the store's back, the image must disappear from the
// advertisement.
func TestAdvertisementIsNotDerivedFromATagAlone(t *testing.T) {
	server, store, _ := newImageServer(t, "node-a")

	if result := postJSON(t, server, "/images", ImportImageRequest{Reference: "wayfinder/fixture:v1"}); result.StatusCode != http.StatusOK {
		t.Fatalf("POST /images status = %d", result.StatusCode)
	}
	var listed ImagesResponse
	getJSON(t, server, "/images", &listed)
	if listed.ImageCount != 1 {
		t.Fatalf("image_count = %d, want 1", listed.ImageCount)
	}

	// Remove the layer. The tag and the manifest remain, so a naive
	// tag-driven listing would still report the image.
	layerDigest := oci.MustParseDigest(listed.Images[0].LayerDigests[0])
	removeBlobFile(t, store, layerDigest)

	var after ImagesResponse
	getJSON(t, server, "/images", &after)
	if after.ImageCount != 0 {
		t.Fatalf("image_count = %d after a layer was removed, want 0: %+v", after.ImageCount, after.Images)
	}
}

// TestImportRejectsBadRequests covers input validation on the import endpoint.
func TestImportRejectsBadRequests(t *testing.T) {
	server, _, _ := newImageServer(t, "node-a")

	cases := map[string]ImportImageRequest{
		"empty reference": {},
		"malformed":       {Reference: "not a reference"},
		"bad scheme":      {Reference: "wayfinder/fixture:v1", Scheme: "ftp"},
		"unusable source": {Reference: "wayfinder/fixture:v1", Source: "http://host with space"},
		"oversized ref":   {Reference: strings.Repeat("a", 600)},
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			result := postJSON(t, server, "/images", body)
			if result.StatusCode != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (body %q)", result.StatusCode, readAll(t, result))
			}
		})
	}
}

// TestImportUnknownImageIsBadGateway proves an upstream miss is reported as an
// upstream problem rather than as a local error.
func TestImportUnknownImageIsBadGateway(t *testing.T) {
	server, _, _ := newImageServer(t, "node-a")
	result := postJSON(t, server, "/images", ImportImageRequest{Reference: "wayfinder/absent:v1"})
	if result.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (body %q)", result.StatusCode, readAll(t, result))
	}
}

// TestImportWithoutContentStoreIsUnavailable proves the endpoint refuses rather
// than silently succeeding.
func TestImportWithoutContentStoreIsUnavailable(t *testing.T) {
	server := NewServer(nil, NewPeerTable(), scoring.NewEngine(config.DefaultConfig().Scoring), "node-b", 0)
	result := postJSON(t, server, "/images", ImportImageRequest{Reference: "wayfinder/fixture:v1"})
	if result.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", result.StatusCode)
	}
}

func TestImagesEndpointRejectsUnsupportedMethods(t *testing.T) {
	server, _, _ := newImageServer(t, "node-a")
	for _, method := range []string{http.MethodDelete, http.MethodPut, http.MethodPatch} {
		recorder := httptest.NewRecorder()
		server.Handler().ServeHTTP(recorder, httptest.NewRequest(method, "/images", nil))
		if recorder.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s /images status = %d, want 405", method, recorder.Code)
		}
		if allow := recorder.Header().Get("Allow"); !strings.Contains(allow, "GET") {
			t.Errorf("%s Allow = %q, want it to include GET", method, allow)
		}
	}
}

// TestImagesVersionedAliasMatches keeps the /api/v1 convention intact.
func TestImagesVersionedAliasMatches(t *testing.T) {
	server, _, _ := newImageServer(t, "node-a")
	var short, versioned ImagesResponse
	shortResult := getJSON(t, server, "/images", &short)
	versionedResult := getJSON(t, server, "/api/v1/images", &versioned)
	if shortResult.StatusCode != versionedResult.StatusCode {
		t.Fatalf("status codes differ: %d vs %d", shortResult.StatusCode, versionedResult.StatusCode)
	}
	if short.Node != versioned.Node || short.ImageCount != versioned.ImageCount {
		t.Error("/images and /api/v1/images disagree")
	}
}

// TestImportRejectsUnknownJSONFields keeps the strict decoding the rest of the
// agent API uses.
func TestImportRejectsUnknownJSONFields(t *testing.T) {
	server, _, _ := newImageServer(t, "node-a")
	recorder := httptest.NewRecorder()
	body := `{"reference":"wayfinder/fixture:v1","surprise":true}`
	server.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/images", strings.NewReader(body)))
	if recorder.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", recorder.Code)
	}
}

func readAll(t *testing.T, response *http.Response) string {
	t.Helper()
	if response.Body == nil {
		return ""
	}
	defer response.Body.Close()
	var builder strings.Builder
	buf := make([]byte, 4096)
	for {
		n, err := response.Body.Read(buf)
		builder.Write(buf[:n])
		if err != nil {
			break
		}
	}
	return builder.String()
}

func decodeJSON(t *testing.T, response *http.Response, out any) {
	t.Helper()
	defer response.Body.Close()
	if err := json.NewDecoder(response.Body).Decode(out); err != nil {
		t.Fatalf("decode response: %v", err)
	}
}

// removeBlobFile deletes a stored blob without touching the tag index, which is
// how a partially-populated store is simulated.
func removeBlobFile(t *testing.T, store *content.Store, digest oci.Digest) {
	t.Helper()
	path := store.Root() + string(os.PathSeparator) + "blobs" + string(os.PathSeparator) +
		oci.DigestAlgorithmSHA256 + string(os.PathSeparator) + digest.Encoded()
	if err := os.Remove(path); err != nil {
		t.Fatalf("remove blob %s: %v", digest, err)
	}
}
