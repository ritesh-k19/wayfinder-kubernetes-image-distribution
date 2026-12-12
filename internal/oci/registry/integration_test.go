package registry_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"wayfinder/internal/oci"
	"wayfinder/internal/oci/content"
	"wayfinder/internal/oci/fixture"
	"wayfinder/internal/oci/registry"
)

// startRegistry boots the registry on a real loopback listener, which is a
// closer approximation of how a container runtime will talk to it than an
// httptest recorder.
func startRegistry(t *testing.T) (baseURL string, image *fixture.Image, shutdown func()) {
	t.Helper()
	store, err := content.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore() error = %v", err)
	}
	image, err = fixture.Ensure(store)
	if err != nil {
		t.Fatalf("Ensure() error = %v", err)
	}
	handler, err := registry.NewHandler(store, nil)
	if err != nil {
		t.Fatalf("NewHandler() error = %v", err)
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen error = %v", err)
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if serveErr := server.Serve(listener); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			t.Logf("registry serve error: %v", serveErr)
		}
	}()

	shutdown = func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
	}
	t.Cleanup(shutdown)

	return "http://" + listener.Addr().String(), image, shutdown
}

func fetch(t *testing.T, url string) (*http.Response, []byte) {
	t.Helper()
	client := &http.Client{Timeout: 20 * time.Second}
	response, err := client.Get(url)
	if err != nil {
		t.Fatalf("GET %s error = %v", url, err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatalf("read %s: %v", url, err)
	}
	return response, body
}

// TestRegistryIntegrationFullPullChain walks the exact sequence a container
// runtime performs: API probe, manifest, config blob, layer blob, and then
// verifies every downloaded byte against its descriptor.
func TestRegistryIntegrationFullPullChain(t *testing.T) {
	baseURL, image, _ := startRegistry(t)
	repository := image.Reference.Name()

	// Step 1: the API version probe. A client that gets a 200 here treats the
	// endpoint as a registry.
	probe, probeBody := fetch(t, baseURL+"/v2/")
	if probe.StatusCode != http.StatusOK {
		t.Fatalf("GET /v2/ status = %d, want 200: %s", probe.StatusCode, probeBody)
	}
	if got := probe.Header.Get("Docker-Distribution-API-Version"); got != registry.APIVersion {
		t.Fatalf("API version header = %q, want %q", got, registry.APIVersion)
	}

	// Step 2: resolve the tag to a manifest.
	manifestURL := baseURL + "/v2/" + repository + "/manifests/" + image.Reference.Tag
	manifestResponse, manifestBytes := fetch(t, manifestURL)
	if manifestResponse.StatusCode != http.StatusOK {
		t.Fatalf("GET manifest status = %d, want 200: %s", manifestResponse.StatusCode, manifestBytes)
	}
	if got := manifestResponse.Header.Get("Content-Type"); got != oci.MediaTypeOCIManifest {
		t.Fatalf("manifest Content-Type = %q, want %q", got, oci.MediaTypeOCIManifest)
	}
	if got := manifestResponse.Header.Get("Docker-Content-Digest"); got != image.Manifest.Digest.String() {
		t.Fatalf("manifest Docker-Content-Digest = %q, want %q", got, image.Manifest.Digest)
	}

	manifest, err := oci.ParseAndVerifyManifest(manifestBytes, image.Manifest.Digest)
	if err != nil {
		t.Fatalf("downloaded manifest is invalid: %v", err)
	}

	// Step 3: fetch the config blob named by the manifest.
	configURL := baseURL + "/v2/" + repository + "/blobs/" + manifest.ConfigDescriptor().Digest.String()
	configResponse, configBytes := fetch(t, configURL)
	if configResponse.StatusCode != http.StatusOK {
		t.Fatalf("GET config status = %d, want 200: %s", configResponse.StatusCode, configBytes)
	}
	if err := verifyAgainst(configBytes, manifest.ConfigDescriptor()); err != nil {
		t.Fatalf("config blob: %v", err)
	}
	if got := configResponse.Header.Get("Content-Length"); got != strconv.Itoa(len(configBytes)) {
		t.Fatalf("config Content-Length = %q, want %d", got, len(configBytes))
	}
	var configDoc map[string]any
	if err := json.Unmarshal(configBytes, &configDoc); err != nil {
		t.Fatalf("config blob is not valid JSON: %v", err)
	}
	if _, ok := configDoc["rootfs"]; !ok {
		t.Fatal("config blob has no rootfs section")
	}

	// Step 4: fetch every layer named by the manifest.
	if len(manifest.LayerDescriptors()) == 0 {
		t.Fatal("manifest declares no layers")
	}
	for i, descriptor := range manifest.LayerDescriptors() {
		layerURL := baseURL + "/v2/" + repository + "/blobs/" + descriptor.Digest.String()
		layerResponse, layerBytes := fetch(t, layerURL)
		if layerResponse.StatusCode != http.StatusOK {
			t.Fatalf("GET layer %d status = %d, want 200: %s", i, layerResponse.StatusCode, layerBytes)
		}
		if err := verifyAgainst(layerBytes, descriptor); err != nil {
			t.Fatalf("layer %d: %v", i, err)
		}
		if got := layerResponse.Header.Get("Docker-Content-Digest"); got != descriptor.Digest.String() {
			t.Fatalf("layer %d digest header = %q, want %q", i, got, descriptor.Digest)
		}
		// The layer must be a real gzip stream, because that is what a runtime
		// will try to decompress.
		reader, err := gzip.NewReader(bytes.NewReader(layerBytes))
		if err != nil {
			t.Fatalf("layer %d is not a gzip stream: %v", i, err)
		}
		plain, err := io.ReadAll(reader)
		reader.Close()
		if err != nil {
			t.Fatalf("layer %d is not decompressible: %v", i, err)
		}
		if len(plain) == 0 {
			t.Fatalf("layer %d decompressed to nothing", i)
		}
	}

	// Step 5: the same manifest must be reachable by digest, which is how a
	// pinned pull resolves.
	byDigest, digestBytes := fetch(t, baseURL+"/v2/"+repository+"/manifests/"+image.Manifest.Digest.String())
	if byDigest.StatusCode != http.StatusOK {
		t.Fatalf("GET manifest by digest status = %d: %s", byDigest.StatusCode, digestBytes)
	}
	if !bytes.Equal(manifestBytes, digestBytes) {
		t.Fatal("manifest by tag and by digest returned different bytes")
	}
}

// TestRegistryIntegrationUnknownContentIs404 checks the negative paths a real
// client hits when it asks for something this mirror does not have.
func TestRegistryIntegrationUnknownContentIs404(t *testing.T) {
	baseURL, image, _ := startRegistry(t)
	repository := image.Reference.Name()

	missingDigest := oci.DigestOf([]byte("not present"))
	if response, _ := fetch(t, baseURL+"/v2/"+repository+"/blobs/"+missingDigest.String()); response.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown blob status = %d, want 404", response.StatusCode)
	}
	if response, _ := fetch(t, baseURL+"/v2/"+repository+"/manifests/v9.9.9"); response.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown tag status = %d, want 404", response.StatusCode)
	}
	// An image that exists upstream but not here must not be reported as a
	// server error; 404 makes the client fall back correctly.
	if response, _ := fetch(t, baseURL+"/v2/library/nginx/manifests/latest"); response.StatusCode != http.StatusNotFound {
		t.Fatalf("foreign repository status = %d, want 404", response.StatusCode)
	}
	// Asking for a config digest on the manifests endpoint is a client error.
	// It must be 400, not 500: a 500 makes a client treat the mirror as broken
	// rather than moving on to the next one.
	response, body := fetch(t, baseURL+"/v2/"+repository+"/manifests/"+image.Config.Digest.String())
	if response.StatusCode != http.StatusBadRequest {
		t.Fatalf("config-as-manifest status = %d, want 400: %s", response.StatusCode, body)
	}
	if !strings.Contains(string(body), "MANIFEST_INVALID") {
		t.Fatalf("error body does not report MANIFEST_INVALID: %s", body)
	}
}

// TestRegistryIntegrationConcurrentBlobFetches exercises the handler the way a
// runtime pulling many layers at once would.
func TestRegistryIntegrationConcurrentBlobFetches(t *testing.T) {
	baseURL, image, _ := startRegistry(t)
	repository := image.Reference.Name()

	paths := []string{
		"/v2/" + repository + "/manifests/" + image.Reference.Tag,
		"/v2/" + repository + "/blobs/" + image.Config.Digest.String(),
		"/v2/" + repository + "/blobs/" + image.Layers[0].Digest.String(),
	}
	client := &http.Client{Timeout: 20 * time.Second}
	results := make(chan int, len(paths)*4)
	for round := 0; round < 4; round++ {
		for _, path := range paths {
			go func(path string) {
				response, err := client.Get(baseURL + path)
				if err != nil {
					results <- 0
					return
				}
				io.Copy(io.Discard, response.Body)
				response.Body.Close()
				results <- response.StatusCode
			}(path)
		}
	}
	for i := 0; i < len(paths)*4; i++ {
		if status := <-results; status != http.StatusOK {
			t.Fatalf("concurrent request status = %d, want 200", status)
		}
	}
}

// TestRegistryIntegrationPersistsAcrossRestart proves the content store is a
// real store rather than process state: a second registry over the same
// directory serves the same image.
func TestRegistryIntegrationPersistsAcrossRestart(t *testing.T) {
	root := t.TempDir()

	firstStore, err := content.NewStore(root)
	if err != nil {
		t.Fatalf("NewStore() error = %v", err)
	}
	image, err := fixture.Ensure(firstStore)
	if err != nil {
		t.Fatalf("Ensure() error = %v", err)
	}

	serve := func(store *content.Store) string {
		handler, err := registry.NewHandler(store, nil)
		if err != nil {
			t.Fatalf("NewHandler() error = %v", err)
		}
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen error = %v", err)
		}
		server := &http.Server{Handler: handler}
		go server.Serve(listener)
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_ = server.Shutdown(ctx)
		})
		return "http://" + listener.Addr().String()
	}

	firstURL := serve(firstStore)
	if response, _ := fetch(t, firstURL+"/v2/"+image.Reference.Name()+"/manifests/"+image.Reference.Tag); response.StatusCode != http.StatusOK {
		t.Fatalf("first registry status = %d, want 200", response.StatusCode)
	}

	// Reopen the same directory, as a restarted process would.
	secondStore, err := content.NewStore(root)
	if err != nil {
		t.Fatalf("reopen NewStore() error = %v", err)
	}
	secondURL := serve(secondStore)
	response, body := fetch(t, secondURL+"/v2/"+image.Reference.Name()+"/manifests/"+image.Reference.Tag)
	if response.StatusCode != http.StatusOK {
		t.Fatalf("second registry status = %d, want 200: %s", response.StatusCode, body)
	}
	if err := image.Manifest.Digest.Verify(body); err != nil {
		t.Fatalf("served manifest after restart does not match the digest: %v", err)
	}

	// The blob layout must be content addressed on disk.
	expected := filepath.Join(secondStore.Root(), "blobs", oci.DigestAlgorithmSHA256, image.Layers[0].Digest.Encoded())
	if _, err := os.Stat(expected); err != nil {
		t.Fatalf("layer blob is not stored at its content address %s: %v", expected, err)
	}
}

func verifyAgainst(content []byte, descriptor oci.Descriptor) error {
	sum := sha256.Sum256(content)
	actual := oci.Digest(oci.DigestAlgorithmSHA256 + ":" + hex.EncodeToString(sum[:]))
	if actual != descriptor.Digest {
		return errors.New("digest mismatch: expected " + string(descriptor.Digest) + ", computed " + string(actual))
	}
	if int64(len(content)) != descriptor.Size {
		return errors.New("size mismatch: expected " + strconv.FormatInt(descriptor.Size, 10) +
			", got " + strconv.Itoa(len(content)))
	}
	return nil
}
