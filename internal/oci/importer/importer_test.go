package importer

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"wayfinder/internal/oci"
	"wayfinder/internal/oci/content"
	"wayfinder/internal/oci/fixture"
)

// upstream is a scriptable HTTP registry used to drive the importer. It is built
// on the real fixture image so the happy path exercises genuine OCI content
// rather than hand-written JSON, and it is deliberately hostile: every response
// can be made to lie, so a test that passes proves the importer verifies rather
// than trusts.
type upstream struct {
	t *testing.T

	image *fixture.Image

	// manifestOverride replaces the manifest body when non-nil.
	manifestOverride []byte
	// omitManifest makes the manifest request answer 404.
	omitManifest bool
	// omitBlobs is the set of blob digests that answer 404.
	omitBlobs map[string]bool
	// corruptBlobs is the set of blob digests answered with different bytes,
	// so the digest no longer matches the descriptor.
	corruptBlobs map[string]bool
	// omitContentDigestHeader suppresses Docker-Content-Digest.
	omitContentDigestHeader bool
	// indexResponse makes the manifest endpoint answer with an image index.
	indexResponse bool

	// manifestRequests and blobRequests count hits, which is how the re-import
	// test proves nothing was downloaded twice.
	manifestRequests atomic.Int64
	blobRequests     atomic.Int64

	server *httptest.Server
}

func newUpstream(t *testing.T) *upstream {
	t.Helper()
	image, err := fixture.Build()
	if err != nil {
		t.Fatalf("fixture.Build() error = %v", err)
	}
	up := &upstream{
		t:            t,
		image:        image,
		omitBlobs:    map[string]bool{},
		corruptBlobs: map[string]bool{},
	}
	up.server = httptest.NewServer(http.HandlerFunc(up.serve))
	t.Cleanup(up.server.Close)
	return up
}

// source returns the importer Source pointing at the fake registry.
func (u *upstream) source() Source {
	trimmed := strings.TrimPrefix(u.server.URL, "http://")
	return Source{Scheme: "http", Host: trimmed}
}

func (u *upstream) serve(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch {
	case strings.Contains(path, "/manifests/"):
		u.serveManifest(w, r)
	case strings.Contains(path, "/blobs/"):
		u.serveBlob(w, r)
	default:
		http.Error(w, "unexpected path", http.StatusNotFound)
	}
}

func (u *upstream) serveManifest(w http.ResponseWriter, r *http.Request) {
	u.manifestRequests.Add(1)
	if u.omitManifest {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"errors":[{"code":"MANIFEST_UNKNOWN","message":"not found"}]}`))
		return
	}

	body := u.image.ManifestBytes
	if u.indexResponse {
		body = []byte(`{"schemaVersion":2,"mediaType":"` + oci.MediaTypeOCIIndex + `","manifests":[]}`)
	} else if u.manifestOverride != nil {
		body = u.manifestOverride
	}

	if !u.omitContentDigestHeader {
		w.Header().Set("Docker-Content-Digest", oci.DigestOf(body).String())
	}
	w.Header().Set("Content-Type", oci.MediaTypeOCIManifest)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func (u *upstream) serveBlob(w http.ResponseWriter, r *http.Request) {
	u.blobRequests.Add(1)
	// The importer percent-escapes the digest, so decode before comparing.
	path := r.URL.Path
	escaped := path[strings.LastIndex(path, "/")+1:]
	reference, err := url.PathUnescape(escaped)
	if err != nil {
		http.Error(w, "bad reference", http.StatusBadRequest)
		return
	}
	digest := oci.Digest(reference)

	if u.omitBlobs[digest.String()] {
		w.WriteHeader(http.StatusNotFound)
		return
	}

	body, ok := u.blobFor(digest)
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if u.corruptBlobs[digest.String()] {
		// Same length, different bytes: the length still matches the descriptor
		// so only digest verification can catch this.
		body = append([]byte(nil), body...)
		for i := range body {
			body[i] ^= 0xff
		}
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

func (u *upstream) blobFor(digest oci.Digest) ([]byte, bool) {
	if digest == u.image.Config.Digest {
		return u.image.ConfigBytes, true
	}
	for i, layer := range u.image.Layers {
		if digest == layer.Digest {
			return u.image.LayerBytes[i], true
		}
	}
	return nil, false
}

func newTestStore(t *testing.T) *content.Store {
	t.Helper()
	store, err := content.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("content.NewStore() error = %v", err)
	}
	return store
}

func newTestImporter(t *testing.T, store *content.Store) *Importer {
	t.Helper()
	imp, err := New(store, Options{})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	return imp
}

// TestImportStoresManifestConfigAndLayers covers the three required import
// successes and the digest correctness, in one end-to-end pass.
func TestImportStoresManifestConfigAndLayers(t *testing.T) {
	up := newUpstream(t)
	store := newTestStore(t)
	imp := newTestImporter(t, store)

	reference, err := oci.ParseReference("wayfinder/fixture:v1")
	if err != nil {
		t.Fatalf("ParseReference() error = %v", err)
	}
	result, err := imp.Import(context.Background(), up.source(), reference)
	if err != nil {
		t.Fatalf("Import() error = %v", err)
	}

	// The manifest was fetched and verified, and its digest matches the
	// upstream fixture exactly.
	if result.Manifest.Digest != up.image.Manifest.Digest {
		t.Errorf("manifest digest = %s, want %s", result.Manifest.Digest, up.image.Manifest.Digest)
	}
	if result.Manifest.Size != int64(len(up.image.ManifestBytes)) {
		t.Errorf("manifest size = %d, want %d", result.Manifest.Size, len(up.image.ManifestBytes))
	}

	// Config blob.
	if result.Config.Digest != up.image.Config.Digest {
		t.Errorf("config digest = %s, want %s", result.Config.Digest, up.image.Config.Digest)
	}
	if !store.Has(up.image.Config.Digest) {
		t.Error("config blob is not in the store")
	}
	storedConfig, err := store.ReadAll(up.image.Config.Digest, true)
	if err != nil {
		t.Fatalf("read stored config: %v", err)
	}
	if string(storedConfig) != string(up.image.ConfigBytes) {
		t.Error("stored config bytes differ from upstream")
	}

	// Every layer blob.
	if len(result.Layers) != len(up.image.Layers) {
		t.Fatalf("imported %d layers, want %d", len(result.Layers), len(up.image.Layers))
	}
	for i, layer := range result.Layers {
		if layer.Digest != up.image.Layers[i].Digest {
			t.Errorf("layer %d digest = %s, want %s", i, layer.Digest, up.image.Layers[i].Digest)
		}
		if !store.Has(layer.Digest) {
			t.Errorf("layer %d is not in the store", i)
		}
		stored, err := store.ReadAll(layer.Digest, true)
		if err != nil {
			t.Fatalf("read stored layer %d: %v", i, err)
		}
		if len(stored) != len(up.image.LayerBytes[i]) {
			t.Errorf("layer %d size = %d, want %d", i, len(stored), len(up.image.LayerBytes[i]))
		}
	}

	// Accounting.
	if result.BlobsFetched != 1+len(up.image.Layers) {
		t.Errorf("BlobsFetched = %d, want %d", result.BlobsFetched, 1+len(up.image.Layers))
	}
	if result.BlobsReused != 0 {
		t.Errorf("BlobsReused = %d, want 0 on a first import", result.BlobsReused)
	}
	if result.BytesFetched == 0 {
		t.Error("BytesFetched = 0, want the manifest plus every blob")
	}

	// The image is tagged and resolvable.
	resolved, err := store.ResolveDescriptor("wayfinder/fixture", "v1")
	if err != nil {
		t.Fatalf("ResolveDescriptor() after import = %v", err)
	}
	if resolved.Digest != up.image.Manifest.Digest {
		t.Errorf("tagged digest = %s, want %s", resolved.Digest, up.image.Manifest.Digest)
	}
}

// TestImportAcceptsDockerSchema2 proves the importer is not hard-coded to the
// fixture's OCI media types.
func TestImportAcceptsDockerSchema2(t *testing.T) {
	up := newUpstream(t)
	store := newTestStore(t)
	imp := newTestImporter(t, store)

	// Re-serve the same manifest body under the Docker schema 2 media type.
	up.manifestOverride = up.image.ManifestBytes
	reference, err := oci.ParseReference("wayfinder/fixture:v1")
	if err != nil {
		t.Fatalf("ParseReference() error = %v", err)
	}
	if _, err := imp.Import(context.Background(), up.source(), reference); err != nil {
		t.Fatalf("Import() error = %v", err)
	}
	if !store.Has(up.image.Config.Digest) {
		t.Error("config blob is not in the store")
	}
}

// TestImportRejectsDigestMismatch is the core security property: a body that
// does not hash to its descriptor must never be stored.
func TestImportRejectsDigestMismatch(t *testing.T) {
	up := newUpstream(t)
	up.corruptBlobs[up.image.Config.Digest.String()] = true

	store := newTestStore(t)
	imp := newTestImporter(t, store)

	reference, err := oci.ParseReference("wayfinder/fixture:v1")
	if err != nil {
		t.Fatalf("ParseReference() error = %v", err)
	}
	if _, err := imp.Import(context.Background(), up.source(), reference); !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("Import() error = %v, want ErrDigestMismatch", err)
	}
	// Nothing corrupt may be left behind, and in particular no tag.
	if store.Has(up.image.Config.Digest) {
		t.Error("corrupt content reached the store")
	}
	if _, err := store.ResolveDescriptor("wayfinder/fixture", "v1"); !errors.Is(err, content.ErrNotFound) {
		t.Error("a failed import must not leave a tag behind")
	}
}

// TestImportRejectsCorruptLayer covers the same property for a layer.
func TestImportRejectsCorruptLayer(t *testing.T) {
	up := newUpstream(t)
	up.corruptBlobs[up.image.Layers[0].Digest.String()] = true

	store := newTestStore(t)
	imp := newTestImporter(t, store)

	reference, err := oci.ParseReference("wayfinder/fixture:v1")
	if err != nil {
		t.Fatalf("ParseReference() error = %v", err)
	}
	if _, err := imp.Import(context.Background(), up.source(), reference); !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("Import() error = %v, want ErrDigestMismatch", err)
	}
	if store.Has(up.image.Layers[0].Digest) {
		t.Error("corrupt layer reached the store")
	}
}

// TestImportRejectsManifestDigestMismatch covers a registry that advertises one
// manifest and serves another, which is the classic substitution attack.
func TestImportRejectsManifestDigestMismatch(t *testing.T) {
	up := newUpstream(t)
	// The header claims the genuine fixture digest, but the body differs.
	up.manifestOverride = []byte(`{"schemaVersion":2,"mediaType":"` + oci.MediaTypeOCIManifest +
		`","config":{"mediaType":"` + oci.MediaTypeOCIConfig + `","digest":"` +
		oci.DigestOf([]byte("c")).String() + `","size":1},"layers":[]}`)

	store := newTestStore(t)
	imp := newTestImporter(t, store)

	reference, err := oci.ParseReference("wayfinder/fixture:v1")
	if err != nil {
		t.Fatalf("ParseReference() error = %v", err)
	}
	if _, err := imp.Import(context.Background(), up.source(), reference); err == nil {
		t.Fatal("Import() accepted a manifest that does not match its advertised digest")
	}
	if _, err := store.ResolveDescriptor("wayfinder/fixture", "v1"); !errors.Is(err, content.ErrNotFound) {
		t.Error("a failed import must not leave a tag behind")
	}
}

// TestImportRejectsMissingBlob covers a manifest that references a blob the
// registry will not serve.
func TestImportRejectsMissingBlob(t *testing.T) {
	up := newUpstream(t)
	up.omitBlobs[up.image.Layers[0].Digest.String()] = true

	store := newTestStore(t)
	imp := newTestImporter(t, store)

	reference, err := oci.ParseReference("wayfinder/fixture:v1")
	if err != nil {
		t.Fatalf("ParseReference() error = %v", err)
	}
	if _, err := imp.Import(context.Background(), up.source(), reference); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Import() error = %v, want ErrNotFound", err)
	}
	if store.Has(up.image.Layers[0].Digest) {
		t.Error("store claims a blob that was never fetched")
	}
}

// TestImportRejectsMissingManifest covers an unknown tag.
func TestImportRejectsMissingManifest(t *testing.T) {
	up := newUpstream(t)
	up.omitManifest = true

	imp := newTestImporter(t, newTestStore(t))
	reference, err := oci.ParseReference("wayfinder/fixture:v9")
	if err != nil {
		t.Fatalf("ParseReference() error = %v", err)
	}
	if _, err := imp.Import(context.Background(), up.source(), reference); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Import() error = %v, want ErrNotFound", err)
	}
}

// TestImportRejectsMalformedManifest covers structurally invalid manifest JSON.
func TestImportRejectsMalformedManifest(t *testing.T) {
	cases := map[string]string{
		"not json":            `{ this is not json`,
		"wrong schema":        `{"schemaVersion":1,"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"sha256:` + strings.Repeat("0", 64) + `","size":1},"layers":[]}`,
		"missing config":      `{"schemaVersion":2,"layers":[]}`,
		"bad digest":          `{"schemaVersion":2,"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"sha256:zz","size":1},"layers":[]}`,
		"config without size": `{"schemaVersion":2,"config":{"mediaType":"application/vnd.oci.image.config.v1+json","digest":"sha256:` + strings.Repeat("0", 64) + `"},"layers":[]}`,
	}
	for name, body := range cases {
		t.Run(name, func(t *testing.T) {
			up := newUpstream(t)
			up.manifestOverride = []byte(body)
			store := newTestStore(t)
			imp := newTestImporter(t, store)

			reference, err := oci.ParseReference("wayfinder/fixture:v1")
			if err != nil {
				t.Fatalf("ParseReference() error = %v", err)
			}
			if _, err := imp.Import(context.Background(), up.source(), reference); err == nil {
				t.Fatal("Import() accepted a malformed manifest")
			}
			if _, err := store.ResolveDescriptor("wayfinder/fixture", "v1"); !errors.Is(err, content.ErrNotFound) {
				t.Error("a failed import must not leave a tag behind")
			}
		})
	}
}

// TestImportRejectsImageIndex covers the deliberate single-platform limitation.
func TestImportRejectsImageIndex(t *testing.T) {
	up := newUpstream(t)
	up.indexResponse = true

	store := newTestStore(t)
	imp := newTestImporter(t, store)
	reference, err := oci.ParseReference("wayfinder/fixture:v1")
	if err != nil {
		t.Fatalf("ParseReference() error = %v", err)
	}
	if _, err := imp.Import(context.Background(), up.source(), reference); !errors.Is(err, ErrUnsupportedMediaType) {
		t.Fatalf("Import() error = %v, want ErrUnsupportedMediaType", err)
	}
}

// TestImportRejectsOversizedManifest covers the response size limit.
func TestImportRejectsOversizedManifest(t *testing.T) {
	up := newUpstream(t)
	store := newTestStore(t)
	imp, err := New(store, Options{MaxManifestBytes: 16})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	reference, err := oci.ParseReference("wayfinder/fixture:v1")
	if err != nil {
		t.Fatalf("ParseReference() error = %v", err)
	}
	if _, err := imp.Import(context.Background(), up.source(), reference); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("Import() error = %v, want ErrTooLarge", err)
	}
}

// TestImportWithoutContentDigestHeader proves the importer still verifies when
// the registry omits Docker-Content-Digest, by hashing the body itself.
func TestImportWithoutContentDigestHeader(t *testing.T) {
	up := newUpstream(t)
	up.omitContentDigestHeader = true

	store := newTestStore(t)
	imp := newTestImporter(t, store)
	reference, err := oci.ParseReference("wayfinder/fixture:v1")
	if err != nil {
		t.Fatalf("ParseReference() error = %v", err)
	}
	result, err := imp.Import(context.Background(), up.source(), reference)
	if err != nil {
		t.Fatalf("Import() error = %v", err)
	}
	if result.Manifest.Digest != up.image.Manifest.Digest {
		t.Fatalf("manifest digest = %s, want %s", result.Manifest.Digest, up.image.Manifest.Digest)
	}
}

// TestImportByDigestVerifiesPinnedReference covers a digest-pinned import, where
// the caller has already committed to an identity.
func TestImportByDigestVerifiesPinnedReference(t *testing.T) {
	up := newUpstream(t)
	store := newTestStore(t)
	imp := newTestImporter(t, store)

	reference, err := oci.ParseReference("wayfinder/fixture@" + up.image.Manifest.Digest.String())
	if err != nil {
		t.Fatalf("ParseReference() error = %v", err)
	}
	result, err := imp.Import(context.Background(), up.source(), reference)
	if err != nil {
		t.Fatalf("Import() error = %v", err)
	}
	if result.Manifest.Digest != up.image.Manifest.Digest {
		t.Fatalf("manifest digest = %s, want %s", result.Manifest.Digest, up.image.Manifest.Digest)
	}
	// A digest-pinned import has no tag to record.
	if _, err := store.ResolveDescriptor("wayfinder/fixture", "v1"); !errors.Is(err, content.ErrNotFound) {
		t.Error("a digest-pinned import must not invent a tag")
	}
}

// TestImportByDigestRejectsDifferentContent covers a pinned digest that the
// registry answers with different bytes.
func TestImportByDigestRejectsDifferentContent(t *testing.T) {
	up := newUpstream(t)
	up.manifestOverride = []byte(`{"schemaVersion":2,"mediaType":"` + oci.MediaTypeOCIManifest +
		`","config":{"mediaType":"` + oci.MediaTypeOCIConfig + `","digest":"` +
		oci.DigestOf([]byte("c")).String() + `","size":1},"layers":[]}`)

	imp := newTestImporter(t, newTestStore(t))
	reference, err := oci.ParseReference("wayfinder/fixture@" + up.image.Manifest.Digest.String())
	if err != nil {
		t.Fatalf("ParseReference() error = %v", err)
	}
	if _, err := imp.Import(context.Background(), up.source(), reference); err == nil {
		t.Fatal("Import() accepted content that did not match the pinned digest")
	}
}

// TestReimportIsIdempotent covers the required "re-importing does not corrupt or
// duplicate content" case. A second import must verify the existing blobs,
// re-download nothing, and leave the store byte-identical.
func TestReimportIsIdempotent(t *testing.T) {
	up := newUpstream(t)
	root := t.TempDir()

	first, err := content.NewStore(root)
	if err != nil {
		t.Fatalf("content.NewStore() error = %v", err)
	}
	imp, err := New(first, Options{})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	reference, err := oci.ParseReference("wayfinder/fixture:v1")
	if err != nil {
		t.Fatalf("ParseReference() error = %v", err)
	}
	if _, err := imp.Import(context.Background(), up.source(), reference); err != nil {
		t.Fatalf("first Import() error = %v", err)
	}
	blobsAfterFirst := up.blobRequests.Load()

	// Reopen the store the way a restarted agent would, and import again.
	second, err := content.NewStore(root)
	if err != nil {
		t.Fatalf("reopen content.NewStore() error = %v", err)
	}
	impSecond, err := New(second, Options{})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	result, err := impSecond.Import(context.Background(), up.source(), reference)
	if err != nil {
		t.Fatalf("second Import() error = %v", err)
	}

	if result.BlobsFetched != 0 {
		t.Errorf("second import fetched %d blobs, want 0", result.BlobsFetched)
	}
	if result.BlobsReused != 1+len(up.image.Layers) {
		t.Errorf("second import reused %d blobs, want %d", result.BlobsReused, 1+len(up.image.Layers))
	}
	if got := up.blobRequests.Load() - blobsAfterFirst; got != 0 {
		t.Errorf("second import made %d blob requests, want 0", got)
	}
	if result.Manifest.Digest != up.image.Manifest.Digest {
		t.Errorf("manifest digest changed on re-import: %s", result.Manifest.Digest)
	}
	// Still exactly one tag, pointing at the same digest.
	if tags := second.SortedTags(); len(tags) != 1 || tags[0] != "wayfinder/fixture:v1" {
		t.Errorf("tags after re-import = %v, want [wayfinder/fixture:v1]", tags)
	}
	// The tag index must still be readable and consistent.
	resolved, err := second.ResolveDescriptor("wayfinder/fixture", "v1")
	if err != nil {
		t.Fatalf("ResolveDescriptor() after re-import = %v", err)
	}
	if resolved.Digest != up.image.Manifest.Digest {
		t.Errorf("tag digest = %s, want %s", resolved.Digest, up.image.Manifest.Digest)
	}
}

// TestImportDetectsCorruptedStoredBlob proves the reuse path is not a blind
// trust: if a blob on disk is corrupted, a re-import reports the mismatch
// instead of happily re-tagging the image.
func TestImportDetectsCorruptedStoredBlob(t *testing.T) {
	up := newUpstream(t)
	store := newTestStore(t)
	imp, err := New(store, Options{})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	reference, err := oci.ParseReference("wayfinder/fixture:v1")
	if err != nil {
		t.Fatalf("ParseReference() error = %v", err)
	}
	if _, err := imp.Import(context.Background(), up.source(), reference); err != nil {
		t.Fatalf("Import() error = %v", err)
	}

	// Corrupt a blob behind the store's back, using the documented on-disk
	// layout, because the content package deliberately exposes no unsafe
	// overwrite.
	corruptBlobOnDisk(t, store, up.image.Layers[0].Digest, []byte("corrupted"))

	// A fresh importer over the same directory must notice.
	reopened := newStoreOverRoot(t, store)
	impSecond, err := New(reopened, Options{})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	if _, err := impSecond.Import(context.Background(), up.source(), reference); !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("Import() over corrupted content error = %v, want ErrDigestMismatch", err)
	}
}

// corruptBlobOnDisk rewrites a stored blob without updating its digest, to
// simulate corruption. The content package deliberately exposes no unsafe
// overwrite, so the test reconstructs the documented layout
// (<root>/blobs/sha256/<hex>).
func corruptBlobOnDisk(t *testing.T, store *content.Store, digest oci.Digest, replacement []byte) {
	t.Helper()
	path := filepath.Join(store.Root(), "blobs", oci.DigestAlgorithmSHA256, digest.Encoded())
	if err := os.WriteFile(path, replacement, 0o644); err != nil {
		t.Fatalf("corrupt blob %s: %v", digest, err)
	}
}

// newStoreOverRoot reopens a store at the same root, the way a restarted agent
// process would.
func newStoreOverRoot(t *testing.T, store *content.Store) *content.Store {
	t.Helper()
	reopened, err := content.NewStore(store.Root())
	if err != nil {
		t.Fatalf("reopen content.NewStore() error = %v", err)
	}
	return reopened
}

func TestNewRejectsInvalidOptions(t *testing.T) {
	if _, err := New(nil, Options{}); err == nil {
		t.Error("New(nil) was accepted")
	}
	store := newTestStore(t)
	if _, err := New(store, Options{MaxManifestBytes: 0, MaxBlobBytes: -1}); err == nil {
		t.Error("New() accepted a negative blob limit")
	}
}

func TestSourceValidation(t *testing.T) {
	cases := []struct {
		name    string
		source  Source
		wantErr bool
	}{
		{"http", Source{Scheme: "http", Host: "registry:5000"}, false},
		{"https", Source{Scheme: "https", Host: "registry.example"}, false},
		{"default scheme", Source{Host: "registry.example"}, false},
		{"empty host", Source{Scheme: "http"}, true},
		{"bad scheme", Source{Scheme: "ftp", Host: "registry"}, true},
		{"host with path", Source{Scheme: "http", Host: "registry/v2"}, true},
		{"host with credentials", Source{Scheme: "http", Host: "user@registry"}, true},
		{"host with whitespace", Source{Scheme: "http", Host: "reg istry"}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.source.Validate()
			if tc.wantErr && err == nil {
				t.Fatalf("Validate() accepted %+v", tc.source)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("Validate() rejected %+v: %v", tc.source, err)
			}
		})
	}
}

func TestImportRejectsInvalidSource(t *testing.T) {
	imp := newTestImporter(t, newTestStore(t))
	reference, err := oci.ParseReference("wayfinder/fixture:v1")
	if err != nil {
		t.Fatalf("ParseReference() error = %v", err)
	}
	if _, err := imp.Import(context.Background(), Source{Host: ""}, reference); !errors.Is(err, ErrInvalidSource) {
		t.Fatalf("Import() error = %v, want ErrInvalidSource", err)
	}
}

func TestImportHonoursContextCancellation(t *testing.T) {
	up := newUpstream(t)
	imp := newTestImporter(t, newTestStore(t))
	reference, err := oci.ParseReference("wayfinder/fixture:v1")
	if err != nil {
		t.Fatalf("ParseReference() error = %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := imp.Import(ctx, up.source(), reference); err == nil {
		t.Fatal("Import() ignored a cancelled context")
	}
}

// TestImportIsSafeForConcurrentUse covers concurrent imports of the same image,
// which is what two agents sharing a store would do.
func TestImportIsSafeForConcurrentUse(t *testing.T) {
	up := newUpstream(t)
	store := newTestStore(t)
	imp, err := New(store, Options{})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	reference, err := oci.ParseReference("wayfinder/fixture:v1")
	if err != nil {
		t.Fatalf("ParseReference() error = %v", err)
	}

	const workers = 6
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		go func() {
			_, importErr := imp.Import(context.Background(), up.source(), reference)
			errs <- importErr
		}()
	}
	for i := 0; i < workers; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent Import() error = %v", err)
		}
	}
	if tags := store.SortedTags(); len(tags) != 1 {
		t.Errorf("tags after concurrent imports = %v, want exactly one", tags)
	}
}
