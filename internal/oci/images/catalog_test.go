package images

import (
	"os"
	"path/filepath"
	"testing"

	"wayfinder/internal/oci"
	"wayfinder/internal/oci/content"
	"wayfinder/internal/oci/fixture"
)

// newSeededStore returns a store holding the deterministic fixture image, which
// stands in for an image that has already been imported.
func newSeededStore(t *testing.T) (*content.Store, *fixture.Image) {
	t.Helper()
	store, err := content.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("content.NewStore() error = %v", err)
	}
	image, err := fixture.Ensure(store)
	if err != nil {
		t.Fatalf("fixture.Ensure() error = %v", err)
	}
	return store, image
}

func newCatalog(t *testing.T, store *content.Store) *Catalog {
	t.Helper()
	catalog, err := NewCatalog(store)
	if err != nil {
		t.Fatalf("NewCatalog() error = %v", err)
	}
	return catalog
}

func TestNewCatalogRequiresStore(t *testing.T) {
	if _, err := NewCatalog(nil); err == nil {
		t.Fatal("NewCatalog(nil) was accepted")
	}
}

// TestImportedImageIsAvailable covers required availability case 1.
func TestImportedImageIsAvailable(t *testing.T) {
	store, image := newSeededStore(t)
	catalog := newCatalog(t, store)

	if !catalog.Has("wayfinder/fixture:v1") {
		t.Fatal("Has() is false for an image that is in the store")
	}
	record, err := catalog.Resolve("wayfinder/fixture:v1")
	if err != nil {
		t.Fatalf("Resolve() error = %v", err)
	}
	if !record.Complete {
		t.Fatalf("record is not complete: %+v", record)
	}
	if record.Reference != "wayfinder/fixture:v1" {
		t.Errorf("reference = %q, want wayfinder/fixture:v1", record.Reference)
	}
	if record.Repository != "wayfinder/fixture" {
		t.Errorf("repository = %q, want wayfinder/fixture", record.Repository)
	}
	if record.Tag != "v1" {
		t.Errorf("tag = %q, want v1", record.Tag)
	}
	// The advertised digest must be the manifest digest, which is the image's
	// identity.
	if record.Digest != image.Manifest.Digest.String() {
		t.Errorf("digest = %q, want %q", record.Digest, image.Manifest.Digest)
	}
	if record.ConfigDigest != image.Config.Digest.String() {
		t.Errorf("config digest = %q, want %q", record.ConfigDigest, image.Config.Digest)
	}
	if len(record.LayerDigests) != len(image.Layers) {
		t.Fatalf("layer digests = %v, want %d entries", record.LayerDigests, len(image.Layers))
	}
	for i, layer := range image.Layers {
		if record.LayerDigests[i] != layer.Digest.String() {
			t.Errorf("layer %d digest = %q, want %q", i, record.LayerDigests[i], layer.Digest)
		}
	}
	if record.SizeBytes != image.Manifest.Size {
		t.Errorf("size = %d, want %d", record.SizeBytes, image.Manifest.Size)
	}
	if record.MediaType != oci.MediaTypeOCIManifest {
		t.Errorf("media type = %q, want %q", record.MediaType, oci.MediaTypeOCIManifest)
	}
}

// TestUnknownImageIsUnavailable covers required availability case 2.
func TestUnknownImageIsUnavailable(t *testing.T) {
	store, _ := newSeededStore(t)
	catalog := newCatalog(t, store)

	for _, reference := range []string{
		"wayfinder/fixture:v2", // unknown tag
		"wayfinder/absent:v1",  // unknown repository
		"other/repo:tag",       // unknown entirely
		"wayfinder/fixture@sha256:" + "0000000000000000000000000000000000000000000000000000000000000000",
	} {
		if catalog.Has(reference) {
			t.Errorf("Has(%q) is true, want false", reference)
		}
		if _, err := catalog.Resolve(reference); err == nil {
			t.Errorf("Resolve(%q) succeeded, want an error", reference)
		}
	}
	// A malformed reference is an error, not a silent "unavailable".
	if catalog.Has("not a reference") {
		t.Error("Has() accepted a malformed reference")
	}
}

// TestResolveDigestIsCorrect covers required availability case 3.
func TestResolveDigestIsCorrect(t *testing.T) {
	store, image := newSeededStore(t)
	catalog := newCatalog(t, store)

	got := catalog.ResolveDigest("wayfinder/fixture:v1")
	if got != image.Manifest.Digest {
		t.Fatalf("ResolveDigest() = %q, want %q", got, image.Manifest.Digest)
	}
	if unknown := catalog.ResolveDigest("wayfinder/absent:v1"); unknown != "" {
		t.Errorf("ResolveDigest() for an unknown image = %q, want the zero digest", unknown)
	}
	// A digest-pinned reference resolves to the same manifest.
	byDigest := catalog.ResolveDigest(image.Manifest.Digest.String())
	if byDigest != image.Manifest.Digest {
		t.Errorf("ResolveDigest(digest) = %q, want %q", byDigest, image.Manifest.Digest)
	}
	if !catalog.HasDigest(image.Manifest.Digest) {
		t.Error("HasDigest() is false for a manifest that is in the store")
	}
	if catalog.HasDigest("") {
		t.Error("HasDigest(\"\") is true, want false")
	}
}

// TestAvailabilitySurvivesReopen covers required availability case 4. The
// catalog keeps no state of its own, so a restarted agent re-derives
// availability from the persisted store.
func TestAvailabilitySurvivesReopen(t *testing.T) {
	root := t.TempDir()

	first, err := content.NewStore(root)
	if err != nil {
		t.Fatalf("content.NewStore() error = %v", err)
	}
	image, err := fixture.Ensure(first)
	if err != nil {
		t.Fatalf("fixture.Ensure() error = %v", err)
	}
	if !newCatalog(t, first).Has("wayfinder/fixture:v1") {
		t.Fatal("Has() is false before reopen")
	}

	second, err := content.NewStore(root)
	if err != nil {
		t.Fatalf("reopen content.NewStore() error = %v", err)
	}
	catalog := newCatalog(t, second)
	if !catalog.Has("wayfinder/fixture:v1") {
		t.Fatal("Has() is false after reopen, so availability did not persist")
	}
	record, err := catalog.Resolve("wayfinder/fixture:v1")
	if err != nil {
		t.Fatalf("Resolve() after reopen error = %v", err)
	}
	if record.Digest != image.Manifest.Digest.String() {
		t.Errorf("digest after reopen = %q, want %q", record.Digest, image.Manifest.Digest)
	}
	if !record.Complete {
		t.Error("record is not complete after reopen")
	}
}

// TestEmptyStoreListsNothing covers the "empty image list" requirement.
func TestEmptyStoreListsNothing(t *testing.T) {
	store, err := content.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("content.NewStore() error = %v", err)
	}
	catalog := newCatalog(t, store)

	all, err := catalog.List()
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(all) != 0 {
		t.Errorf("List() = %v, want empty", all)
	}
	complete, err := catalog.ListComplete()
	if err != nil {
		t.Fatalf("ListComplete() error = %v", err)
	}
	if len(complete) != 0 {
		t.Errorf("ListComplete() = %v, want empty", complete)
	}
	if catalog.Has("wayfinder/fixture:v1") {
		t.Error("Has() is true in an empty store")
	}
}

// TestListCoversMultipleImages covers the "multiple images" requirement.
func TestListCoversMultipleImages(t *testing.T) {
	store := newTestStoreMultiple(t)
	catalog := newCatalog(t, store)

	all, err := catalog.List()
	if err != nil {
		t.Fatalf("List() error = %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("List() returned %d records, want 3: %v", len(all), referencesOf(all))
	}
	// Sorted by reference, so the advertisement is stable across calls.
	want := []string{"alpha/app:v1", "beta/app:v1", "wayfinder/fixture:v1"}
	for i, record := range all {
		if record.Reference != want[i] {
			t.Errorf("record %d = %q, want %q", i, record.Reference, want[i])
		}
		if !record.Complete {
			t.Errorf("record %q is not complete", record.Reference)
		}
	}
	complete, err := catalog.ListComplete()
	if err != nil {
		t.Fatalf("ListComplete() error = %v", err)
	}
	if len(complete) != 3 {
		t.Errorf("ListComplete() returned %d, want 3", len(complete))
	}
}

// TestTagWithoutContentIsNotAdvertised is the requirement that availability must
// not follow from a tag alone. A tag whose blobs are gone must be reported
// incomplete, and excluded from ListComplete.
func TestTagWithoutContentIsNotAdvertised(t *testing.T) {
	store, image := newSeededStore(t)
	catalog := newCatalog(t, store)

	// Remove a layer behind the store's back, leaving the tag and the manifest
	// in place. The content package exposes no delete, which is deliberate, so
	// the test removes the file directly.
	layerPath := filepath.Join(store.Root(), "blobs", oci.DigestAlgorithmSHA256, image.Layers[0].Digest.Encoded())
	if err := os.Remove(layerPath); err != nil {
		t.Fatalf("remove layer: %v", err)
	}

	if catalog.Has("wayfinder/fixture:v1") {
		t.Error("Has() is true although a layer is missing")
	}
	record, err := catalog.Resolve("wayfinder/fixture:v1")
	if err != nil {
		t.Fatalf("Resolve() error = %v", err)
	}
	if record.Complete {
		t.Error("record reports complete although a layer is missing")
	}
	if len(record.Missing) != 1 || record.Missing[0] != image.Layers[0].Digest.String() {
		t.Errorf("missing = %v, want [%s]", record.Missing, image.Layers[0].Digest)
	}
	// List still shows it, for diagnosability, but ListComplete must not.
	complete, err := catalog.ListComplete()
	if err != nil {
		t.Fatalf("ListComplete() error = %v", err)
	}
	if len(complete) != 0 {
		t.Errorf("ListComplete() = %v, want empty when a layer is missing", referencesOf(complete))
	}
}

// TestCorruptManifestIsNotAvailable proves availability requires verified
// content, not merely a readable file.
func TestCorruptManifestIsNotAvailable(t *testing.T) {
	store, image := newSeededStore(t)
	catalog := newCatalog(t, store)

	manifestPath := filepath.Join(store.Root(), "blobs", oci.DigestAlgorithmSHA256, image.Manifest.Digest.Encoded())
	if err := os.WriteFile(manifestPath, []byte("not a manifest"), 0o644); err != nil {
		t.Fatalf("corrupt manifest: %v", err)
	}
	if catalog.Has("wayfinder/fixture:v1") {
		t.Error("Has() is true although the manifest no longer matches its digest")
	}
}

// TestMissingConfigIsNotAvailable covers the config half of completeness.
func TestMissingConfigIsNotAvailable(t *testing.T) {
	store, image := newSeededStore(t)
	catalog := newCatalog(t, store)

	configPath := filepath.Join(store.Root(), "blobs", oci.DigestAlgorithmSHA256, image.Config.Digest.Encoded())
	if err := os.Remove(configPath); err != nil {
		t.Fatalf("remove config: %v", err)
	}
	record, err := catalog.Resolve("wayfinder/fixture:v1")
	if err != nil {
		t.Fatalf("Resolve() error = %v", err)
	}
	if record.Complete {
		t.Error("record reports complete although the config is missing")
	}
	if catalog.HasDigest(image.Manifest.Digest) {
		t.Error("HasDigest() is true although the config is missing")
	}
}

// TestCatalogIsSafeForConcurrentReads covers concurrent availability checks,
// which is what an HTTP handler serving /images does.
func TestCatalogIsSafeForConcurrentReads(t *testing.T) {
	store, _ := newSeededStore(t)
	catalog := newCatalog(t, store)

	const workers = 8
	errs := make(chan error, workers)
	for i := 0; i < workers; i++ {
		go func() {
			for j := 0; j < 50; j++ {
				if !catalog.Has("wayfinder/fixture:v1") {
					errs <- errMissing
					return
				}
				if _, err := catalog.List(); err != nil {
					errs <- err
					return
				}
			}
			errs <- nil
		}()
	}
	for i := 0; i < workers; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent availability check error = %v", err)
		}
	}
}

// newTestStoreMultiple builds a store with three distinct tagged images, using
// real manifests so the completeness walk has something to verify.
func newTestStoreMultiple(t *testing.T) *content.Store {
	t.Helper()
	store, err := content.NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("content.NewStore() error = %v", err)
	}
	if _, err := fixture.Ensure(store); err != nil {
		t.Fatalf("fixture.Ensure() error = %v", err)
	}
	for _, name := range []string{"alpha/app:v1", "beta/app:v1"} {
		if err := storeTinyImage(store, name); err != nil {
			t.Fatalf("store %s: %v", name, err)
		}
	}
	return store
}

// storeTinyImage writes a minimal but valid single-layer image under a tag.
func storeTinyImage(store *content.Store, reference string) error {
	parsed, err := oci.ParseReference(reference)
	if err != nil {
		return err
	}
	configBytes := []byte(`{"architecture":"amd64","os":"linux","rootfs":{"type":"layers","diff_ids":["` +
		oci.DigestOf([]byte("tiny")).String() + `"]}}`)
	layerBytes := []byte("tiny layer")

	configDescriptor, err := store.Put(oci.MediaTypeOCIConfig, configBytes)
	if err != nil {
		return err
	}
	layerDescriptor, err := store.Put(oci.MediaTypeOCILayer, layerBytes)
	if err != nil {
		return err
	}
	manifest := oci.Manifest{
		SchemaVersion: oci.SchemaVersion,
		MediaType:     oci.MediaTypeOCIManifest,
		Config:        configDescriptor,
		Layers:        []oci.Descriptor{layerDescriptor},
	}
	manifestBytes, err := manifest.Marshal()
	if err != nil {
		return err
	}
	manifestDescriptor, err := store.Put(oci.MediaTypeOCIManifest, manifestBytes)
	if err != nil {
		return err
	}
	return store.Tag(parsed.Repository, parsed.Tag, manifestDescriptor)
}

func referencesOf(records []Record) []string {
	out := make([]string, 0, len(records))
	for _, record := range records {
		out = append(out, record.Reference)
	}
	return out
}

var errMissing = errNotAvailableSentinel{}

type errNotAvailableSentinel struct{}

func (errNotAvailableSentinel) Error() string { return "catalog reported a missing image as available" }
