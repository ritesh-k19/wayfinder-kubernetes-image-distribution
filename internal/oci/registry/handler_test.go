package registry

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"wayfinder/internal/oci"
	"wayfinder/internal/oci/content"
	"wayfinder/internal/oci/fixture"
)

func newTestHandler(t *testing.T) (*httptest.Server, *content.Store, *fixture.Image) {
	t.Helper()
	store, err := content.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore() error = %v", err)
	}
	image, err := fixture.Ensure(store)
	if err != nil {
		t.Fatalf("Ensure() error = %v", err)
	}
	handler, err := NewHandler(store, nil)
	if err != nil {
		t.Fatalf("NewHandler() error = %v", err)
	}
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return server, store, image
}

func get(t *testing.T, server *httptest.Server, path string) (*http.Response, []byte) {
	t.Helper()
	response, err := server.Client().Get(server.URL + path)
	if err != nil {
		t.Fatalf("GET %s error = %v", path, err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read body for %s: %v", path, err)
	}
	return response, body
}

func TestNewHandlerRequiresStore(t *testing.T) {
	if _, err := NewHandler(nil, nil); err == nil {
		t.Fatal("NewHandler() accepted a nil store")
	}
}

func TestAPIVersionEndpoint(t *testing.T) {
	server, _, _ := newTestHandler(t)
	response, body := get(t, server, "/v2/")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", response.StatusCode, body)
	}
	if got := response.Header.Get(APIVersionHeader); got != APIVersion {
		t.Fatalf("%s = %q, want %q", APIVersionHeader, got, APIVersion)
	}

	// /v2 without the trailing slash is also accepted, since some clients use it.
	response, _ = get(t, server, "/v2")
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status for /v2 = %d, want 200", response.StatusCode)
	}
}

func TestAPIVersionRejectsNonGet(t *testing.T) {
	server, _, _ := newTestHandler(t)
	request, err := http.NewRequest(http.MethodPost, server.URL+"/v2/", nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatalf("POST /v2/ error = %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("status = %d, want 405", response.StatusCode)
	}
	if got := response.Header.Get("Allow"); !strings.Contains(got, "GET") {
		t.Fatalf("Allow = %q, want it to include GET", got)
	}
}

func TestGetManifestByTagAndDigest(t *testing.T) {
	server, _, image := newTestHandler(t)

	byTag, body := get(t, server, "/v2/"+image.Reference.Name()+"/manifests/"+image.Reference.Tag)
	if byTag.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", byTag.StatusCode, body)
	}
	if got := byTag.Header.Get("Content-Type"); got != oci.MediaTypeOCIManifest {
		t.Fatalf("Content-Type = %q, want %q", got, oci.MediaTypeOCIManifest)
	}
	if got := byTag.Header.Get(ContentDigestHeader); got != image.Manifest.Digest.String() {
		t.Fatalf("%s = %q, want %q", ContentDigestHeader, got, image.Manifest.Digest)
	}
	if got := byTag.Header.Get("Content-Length"); got != strconv.Itoa(len(image.ManifestBytes)) {
		t.Fatalf("Content-Length = %q, want %d", got, len(image.ManifestBytes))
	}
	if err := image.Manifest.Digest.Verify(body); err != nil {
		t.Fatalf("served manifest bytes do not match the digest: %v", err)
	}
	parsed, err := oci.ParseAndVerifyManifest(body, image.Manifest.Digest)
	if err != nil {
		t.Fatalf("served manifest is not valid: %v", err)
	}
	if parsed.ConfigDescriptor().Digest != image.Config.Digest {
		t.Fatal("served manifest references a different config")
	}

	byDigest, body := get(t, server, "/v2/"+image.Reference.Name()+"/manifests/"+image.Manifest.Digest.String())
	if byDigest.StatusCode != http.StatusOK {
		t.Fatalf("status by digest = %d, want 200: %s", byDigest.StatusCode, body)
	}
	if err := image.Manifest.Digest.Verify(body); err != nil {
		t.Fatalf("manifest by digest returned different bytes: %v", err)
	}
}

func TestGetConfigBlob(t *testing.T) {
	server, _, image := newTestHandler(t)
	response, body := get(t, server, "/v2/"+image.Reference.Name()+"/blobs/"+image.Config.Digest.String())
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", response.StatusCode, body)
	}
	if got := response.Header.Get(ContentDigestHeader); got != image.Config.Digest.String() {
		t.Fatalf("%s = %q, want %q", ContentDigestHeader, got, image.Config.Digest)
	}
	if got := response.Header.Get("Content-Length"); got != strconv.Itoa(len(image.ConfigBytes)) {
		t.Fatalf("Content-Length = %q, want %d", got, len(image.ConfigBytes))
	}
	if err := image.Config.Digest.Verify(body); err != nil {
		t.Fatalf("served config does not match the descriptor: %v", err)
	}
	if !strings.HasPrefix(string(body), "{") {
		t.Fatal("served config is not JSON")
	}
}

func TestGetLayerBlob(t *testing.T) {
	server, _, image := newTestHandler(t)
	response, body := get(t, server, "/v2/"+image.Reference.Name()+"/blobs/"+image.Layers[0].Digest.String())
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200: %s", response.StatusCode, body)
	}
	if got := response.Header.Get(ContentDigestHeader); got != image.Layers[0].Digest.String() {
		t.Fatalf("%s = %q, want %q", ContentDigestHeader, got, image.Layers[0].Digest)
	}
	if err := image.Layers[0].Digest.Verify(body); err != nil {
		t.Fatalf("served layer does not match the descriptor: %v", err)
	}
}

func TestUnknownBlobIsNotFound(t *testing.T) {
	server, _, image := newTestHandler(t)
	unknown := oci.DigestOf([]byte("no-such-blob"))
	response, body := get(t, server, "/v2/"+image.Reference.Name()+"/blobs/"+unknown.String())
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404: %s", response.StatusCode, body)
	}
	if !strings.Contains(string(body), codeBlobUnknown) {
		t.Fatalf("error body does not report %s: %s", codeBlobUnknown, body)
	}
}

func TestUnknownManifestIsNotFound(t *testing.T) {
	server, _, image := newTestHandler(t)
	response, body := get(t, server, "/v2/"+image.Reference.Name()+"/manifests/does-not-exist")
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404: %s", response.StatusCode, body)
	}
	if !strings.Contains(string(body), codeManifestUnknown) {
		t.Fatalf("error body does not report %s: %s", codeManifestUnknown, body)
	}

	// A manifest that exists but is tagged under an unknown repository is also
	// not found, because the tag index is per repository.
	response, _ = get(t, server, "/v2/some/other/manifests/"+image.Reference.Tag)
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("status for wrong repository = %d, want 404", response.StatusCode)
	}
}

func TestMalformedBlobDigestIsBadRequest(t *testing.T) {
	server, _, image := newTestHandler(t)
	cases := map[string]string{
		"not a digest":  "not-a-digest",
		"bad algorithm": "md5:0123456789abcdef0123456789abcdef",
		"short hex":     "sha256:abc",
	}
	for name, reference := range cases {
		t.Run(name, func(t *testing.T) {
			response, body := get(t, server, "/v2/"+image.Reference.Name()+"/blobs/"+reference)
			if response.StatusCode != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400: %s", response.StatusCode, body)
			}
			if !strings.Contains(string(body), codeDigestInvalid) {
				t.Fatalf("error body does not report %s: %s", codeDigestInvalid, body)
			}
		})
	}
}

func TestMalformedPathsAreRejected(t *testing.T) {
	server, _, _ := newTestHandler(t)
	for _, path := range []string{
		"/v2/wayfinder/fixture/blobs",
		"/v2/wayfinder/fixture/manifests",
		"/not-v2/something",
		"/v2/wayfinder/fixture/tags/list",
	} {
		t.Run(path, func(t *testing.T) {
			response, _ := get(t, server, path)
			if response.StatusCode != http.StatusNotFound {
				t.Fatalf("status = %d, want 404", response.StatusCode)
			}
		})
	}
}

func TestUnsupportedMethodsAreRejected(t *testing.T) {
	server, _, image := newTestHandler(t)
	paths := []string{
		"/v2/" + image.Reference.Name() + "/manifests/" + image.Reference.Tag,
		"/v2/" + image.Reference.Name() + "/blobs/" + image.Config.Digest.String(),
	}
	for _, path := range paths {
		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch} {
			request, err := http.NewRequest(method, server.URL+path, nil)
			if err != nil {
				t.Fatalf("new request: %v", err)
			}
			response, err := server.Client().Do(request)
			if err != nil {
				t.Fatalf("%s %s error = %v", method, path, err)
			}
			response.Body.Close()
			if response.StatusCode != http.StatusMethodNotAllowed {
				t.Fatalf("%s %s status = %d, want 405", method, path, response.StatusCode)
			}
		}
	}
}

func TestHeadIsSupported(t *testing.T) {
	server, _, image := newTestHandler(t)
	request, err := http.NewRequest(http.MethodHead, server.URL+"/v2/"+image.Reference.Name()+"/manifests/"+image.Reference.Tag, nil)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	response, err := server.Client().Do(request)
	if err != nil {
		t.Fatalf("HEAD error = %v", err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", response.StatusCode)
	}
	if got := response.Header.Get("Content-Length"); got != strconv.Itoa(len(image.ManifestBytes)) {
		t.Fatalf("HEAD Content-Length = %q, want %d", got, len(image.ManifestBytes))
	}
}

func TestErrorBodyIsValidOCIErrorDocument(t *testing.T) {
	server, _, image := newTestHandler(t)
	_, body := get(t, server, "/v2/"+image.Reference.Name()+"/blobs/"+oci.DigestOf([]byte("absent")).String())

	var decoded errorBody
	if err := json.Unmarshal(body, &decoded); err != nil {
		t.Fatalf("error body is not valid JSON: %v", err)
	}
	if len(decoded.Errors) != 1 {
		t.Fatalf("error document has %d entries, want 1", len(decoded.Errors))
	}
	if decoded.Errors[0].Code == "" || decoded.Errors[0].Message == "" {
		t.Fatalf("error entry is incomplete: %+v", decoded.Errors[0])
	}
}

func TestIndexContentIsRejectedAsUnsupported(t *testing.T) {
	store, err := content.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore() error = %v", err)
	}
	// Store something typed as an index to confirm the handler refuses it
	// instead of serving it as a manifest.
	index := []byte(`{"schemaVersion":2}`)
	descriptor, err := store.Put(oci.MediaTypeOCIIndex, index)
	if err != nil {
		t.Fatalf("Put() error = %v", err)
	}
	if err := store.Tag("demo/app", "v1", descriptor); err != nil {
		t.Fatalf("Tag() error = %v", err)
	}
	handler, err := NewHandler(store, nil)
	if err != nil {
		t.Fatalf("NewHandler() error = %v", err)
	}
	server := httptest.NewServer(handler)
	defer server.Close()

	response, body := get(t, server, "/v2/demo/app/manifests/v1")
	// The content exists but cannot be served as a single-platform manifest.
	// Per the distribution spec that is 400 MANIFEST_INVALID, not 404, so the
	// client knows to try another mirror instead of reporting a broken
	// registry.
	if response.StatusCode != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 for an index: %s", response.StatusCode, body)
	}
	if !strings.Contains(string(body), "multi-platform") {
		t.Fatalf("error body does not explain the index limitation: %s", body)
	}
}

// TestNonManifestContentUnderManifestReferenceIsBadRequest covers a client
// that asks for a config or layer digest on the manifests endpoint. That is a
// malformed request, not a server fault, so it must not answer 500.
func TestNonManifestContentUnderManifestReferenceIsBadRequest(t *testing.T) {
	server, _, image := newTestHandler(t)

	for _, digest := range []oci.Digest{image.Config.Digest, image.Layers[0].Digest} {
		response, body := get(t, server, "/v2/"+image.Reference.Name()+"/manifests/"+digest.String())
		if response.StatusCode != http.StatusBadRequest {
			t.Fatalf("status for %s = %d, want 400: %s", digest, response.StatusCode, body)
		}
		if !strings.Contains(string(body), codeManifestInvalid) {
			t.Fatalf("error body does not report %s: %s", codeManifestInvalid, body)
		}
	}
}

func TestCorruptedManifestIsNotServed(t *testing.T) {
	store, err := content.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore() error = %v", err)
	}
	image, err := fixture.Ensure(store)
	if err != nil {
		t.Fatalf("Ensure() error = %v", err)
	}
	handler, err := NewHandler(store, nil)
	if err != nil {
		t.Fatalf("NewHandler() error = %v", err)
	}
	server := httptest.NewServer(handler)
	defer server.Close()

	// Corrupt the stored manifest bytes after they were hashed, so the content
	// no longer matches the address it is served under.
	if err := overwriteStoredBlob(store, image.Manifest.Digest, []byte("corrupted manifest")); err != nil {
		t.Fatalf("corrupt manifest: %v", err)
	}

	response, body := get(t, server, "/v2/"+image.Reference.Name()+"/manifests/"+image.Reference.Tag)
	if response.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500 for corrupted content: %s", response.StatusCode, body)
	}
	if strings.Contains(string(body), "corrupted manifest") {
		t.Fatalf("corrupt bytes must not be served: %s", body)
	}
}

// overwriteStoredBlob rewrites a blob on disk without updating its digest, to
// simulate corruption. The path mirrors the store's documented layout
// (<root>/blobs/sha256/<hex>); the content package deliberately exposes no
// unsafe overwrite.
func overwriteStoredBlob(store *content.Store, digest oci.Digest, content []byte) error {
	path := filepath.Join(store.Root(), "blobs", oci.DigestAlgorithmSHA256, digest.Encoded())
	return os.WriteFile(path, content, 0o644)
}
