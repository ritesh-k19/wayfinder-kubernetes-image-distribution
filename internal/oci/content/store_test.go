package content

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"wayfinder/internal/oci"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	store, err := NewStore(t.TempDir())
	if err != nil {
		t.Fatalf("NewStore() error = %v", err)
	}
	return store
}

func TestNewStoreCreatesLayout(t *testing.T) {
	root := t.TempDir()
	store, err := NewStore(root)
	if err != nil {
		t.Fatalf("NewStore() error = %v", err)
	}
	if !filepath.IsAbs(store.Root()) {
		t.Fatalf("Root() = %q, want an absolute path", store.Root())
	}
	blobs := filepath.Join(store.Root(), blobsDirName, oci.DigestAlgorithmSHA256)
	info, err := os.Stat(blobs)
	if err != nil {
		t.Fatalf("blob directory missing: %v", err)
	}
	if !info.IsDir() {
		t.Fatal("blob path is not a directory")
	}
}

func TestNewStoreRejectsEmptyRoot(t *testing.T) {
	if _, err := NewStore("  "); err == nil {
		t.Fatal("NewStore() accepted an empty root")
	}
}

func TestPutAndHasAndOpen(t *testing.T) {
	store := newTestStore(t)
	content := []byte("wayfinder-config-blob")
	digest := oci.DigestOf(content)

	if store.Has(digest) {
		t.Fatal("Has() is true before the blob is stored")
	}

	descriptor, err := store.Put(oci.MediaTypeOCIConfig, content)
	if err != nil {
		t.Fatalf("Put() error = %v", err)
	}
	if descriptor.Digest != digest {
		t.Fatalf("descriptor digest = %s, want %s", descriptor.Digest, digest)
	}
	if descriptor.Size != int64(len(content)) {
		t.Fatalf("descriptor size = %d, want %d", descriptor.Size, len(content))
	}
	if descriptor.MediaType != oci.MediaTypeOCIConfig {
		t.Fatalf("descriptor media type = %q", descriptor.MediaType)
	}
	if !store.Has(digest) {
		t.Fatal("Has() is false after the blob is stored")
	}

	size, err := store.Size(digest)
	if err != nil {
		t.Fatalf("Size() error = %v", err)
	}
	if size != int64(len(content)) {
		t.Fatalf("Size() = %d, want %d", size, len(content))
	}

	reader, err := store.Open(digest)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}
	got, err := io.ReadAll(reader)
	reader.Close()
	if err != nil {
		t.Fatalf("read blob: %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("Open() returned %q, want %q", got, content)
	}
}

func TestStatReturnsMediaType(t *testing.T) {
	store := newTestStore(t)
	content := []byte("layer")
	digest := oci.DigestOf(content)
	if _, err := store.Put(oci.MediaTypeOCILayer, content); err != nil {
		t.Fatalf("Put() error = %v", err)
	}
	descriptor, err := store.Stat(digest)
	if err != nil {
		t.Fatalf("Stat() error = %v", err)
	}
	if descriptor.MediaType != oci.MediaTypeOCILayer {
		t.Fatalf("Stat().MediaType = %q, want %q", descriptor.MediaType, oci.MediaTypeOCILayer)
	}
	if descriptor.Size != int64(len(content)) {
		t.Fatalf("Stat().Size = %d, want %d", descriptor.Size, len(content))
	}
}

func TestUnknownDigestIsNotFound(t *testing.T) {
	store := newTestStore(t)
	unknown := oci.DigestOf([]byte("never-stored"))

	if store.Has(unknown) {
		t.Fatal("Has() is true for an unknown digest")
	}
	if _, err := store.Size(unknown); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Size() error = %v, want ErrNotFound", err)
	}
	if _, err := store.Stat(unknown); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Stat() error = %v, want ErrNotFound", err)
	}
	if _, err := store.Open(unknown); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Open() error = %v, want ErrNotFound", err)
	}
	if _, err := store.ReadAll(unknown, true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ReadAll() error = %v, want ErrNotFound", err)
	}
}

func TestPutVerifiedRejectsDigestMismatch(t *testing.T) {
	store := newTestStore(t)
	content := []byte("real-content")
	wrongDigest := oci.DigestOf([]byte("different-content"))

	descriptor, err := store.PutVerified(oci.MediaTypeOCILayer, content, wrongDigest)
	if err == nil {
		t.Fatal("PutVerified() accepted a digest mismatch")
	}
	if !errors.Is(err, ErrDigestMismatch) {
		t.Fatalf("error = %v, want ErrDigestMismatch", err)
	}
	if descriptor.Digest != "" {
		t.Fatal("a rejected Put must not return a descriptor")
	}
	if store.Has(wrongDigest) {
		t.Fatal("a rejected blob must not be stored")
	}
	// The content must not be stored under its real digest either, because the
	// call was rejected as a whole.
	if store.Has(oci.DigestOf(content)) {
		t.Fatal("rejected content leaked into the store")
	}
}

func TestPutVerifiedAcceptsMatchingDigest(t *testing.T) {
	store := newTestStore(t)
	content := []byte("matching")
	digest := oci.DigestOf(content)
	if _, err := store.PutVerified(oci.MediaTypeOCILayer, content, digest); err != nil {
		t.Fatalf("PutVerified() error = %v", err)
	}
	if !store.Has(digest) {
		t.Fatal("Has() is false after a verified Put")
	}
}

func TestPutVerifiedRejectsMalformedExpectedDigest(t *testing.T) {
	store := newTestStore(t)
	if _, err := store.PutVerified(oci.MediaTypeOCILayer, []byte("x"), "not-a-digest"); err == nil {
		t.Fatal("PutVerified() accepted a malformed expected digest")
	}
}

func TestReadAllVerifiesStoredBytes(t *testing.T) {
	store := newTestStore(t)
	content := []byte("verify-me")
	digest := oci.DigestOf(content)
	if _, err := store.Put(oci.MediaTypeOCILayer, content); err != nil {
		t.Fatalf("Put() error = %v", err)
	}
	if _, err := store.ReadAll(digest, true); err != nil {
		t.Fatalf("ReadAll(verify) error = %v", err)
	}

	// Corrupt the blob on disk; verification must now fail.
	path, err := store.blobPath(digest)
	if err != nil {
		t.Fatalf("blobPath() error = %v", err)
	}
	if err := os.WriteFile(path, []byte("corrupted!"), 0o644); err != nil {
		t.Fatalf("corrupt blob: %v", err)
	}
	if _, err := store.ReadAll(digest, true); err == nil {
		t.Fatal("ReadAll(verify) accepted corrupted content")
	}
	// Without verification the bytes are returned as-is, which documents that
	// verification is opt-in on read.
	got, err := store.ReadAll(digest, false)
	if err != nil {
		t.Fatalf("ReadAll(no verify) error = %v", err)
	}
	if string(got) != "corrupted!" {
		t.Fatalf("ReadAll(no verify) = %q", got)
	}
}

func TestPutReader(t *testing.T) {
	store := newTestStore(t)
	content := bytes.Repeat([]byte("streamed-layer-"), 4096)

	descriptor, err := store.PutReader(oci.MediaTypeOCILayer, bytes.NewReader(content))
	if err != nil {
		t.Fatalf("PutReader() error = %v", err)
	}
	if descriptor.Digest != oci.DigestOf(content) {
		t.Fatalf("digest = %s, want %s", descriptor.Digest, oci.DigestOf(content))
	}
	if descriptor.Size != int64(len(content)) {
		t.Fatalf("size = %d, want %d", descriptor.Size, len(content))
	}
	got, err := store.ReadAll(descriptor.Digest, true)
	if err != nil {
		t.Fatalf("ReadAll() error = %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Fatal("streamed content did not round trip")
	}
}

func TestPutReaderPropagatesReadError(t *testing.T) {
	store := newTestStore(t)
	failing := io.MultiReader(strings.NewReader("partial"), errReader{})
	if _, err := store.PutReader(oci.MediaTypeOCILayer, failing); err == nil {
		t.Fatal("PutReader() ignored a read failure")
	}
}

type errReader struct{}

func (errReader) Read([]byte) (int, error) { return 0, errors.New("read failed") }

func TestTagAndResolve(t *testing.T) {
	store := newTestStore(t)
	manifest := []byte(`{"schemaVersion":2}`)
	digest := oci.DigestOf(manifest)
	descriptor, err := store.Put(oci.MediaTypeOCIManifest, manifest)
	if err != nil {
		t.Fatalf("Put() error = %v", err)
	}

	// Tagging content that is not stored must fail.
	if err := store.Tag("demo/app", "v1", oci.Descriptor{MediaType: oci.MediaTypeOCIManifest, Digest: oci.DigestOf([]byte("absent")), Size: 1}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Tag() on missing content = %v, want ErrNotFound", err)
	}
	if err := store.Tag("", "v1", descriptor); err == nil {
		t.Fatal("Tag() accepted an empty repository")
	}
	if err := store.Tag("demo/app", "", descriptor); err == nil {
		t.Fatal("Tag() accepted an empty tag")
	}

	if err := store.Tag("demo/app", "v1", descriptor); err != nil {
		t.Fatalf("Tag() error = %v", err)
	}
	resolved, err := store.ResolveDescriptor("demo/app", "v1")
	if err != nil {
		t.Fatalf("ResolveDescriptor() error = %v", err)
	}
	if resolved.Digest != digest {
		t.Fatalf("resolved digest = %s, want %s", resolved.Digest, digest)
	}

	// A digest reference resolves directly.
	byDigest, err := store.ResolveDescriptor("demo/app", digest.String())
	if err != nil {
		t.Fatalf("ResolveDescriptor(digest) error = %v", err)
	}
	if byDigest.Digest != digest {
		t.Fatalf("resolved digest = %s, want %s", byDigest.Digest, digest)
	}

	if _, err := store.ResolveDescriptor("demo/app", "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ResolveDescriptor(missing) = %v, want ErrNotFound", err)
	}
	if _, err := store.ResolveDescriptor("demo/app", ""); err == nil {
		t.Fatal("ResolveDescriptor() accepted an empty reference")
	}
	if _, err := store.ResolveDescriptor("demo/app", "sha256:nothex"); err == nil {
		t.Fatal("ResolveDescriptor() accepted a malformed digest")
	}

	tags := store.SortedTags()
	if len(tags) != 1 || tags[0] != "demo/app:v1" {
		t.Fatalf("SortedTags() = %v, want [demo/app:v1]", tags)
	}
}

func TestTagsPersistAcrossReopen(t *testing.T) {
	root := t.TempDir()
	first, err := NewStore(root)
	if err != nil {
		t.Fatalf("NewStore() error = %v", err)
	}
	content := []byte("persisted-manifest")
	descriptor, err := first.Put(oci.MediaTypeOCIManifest, content)
	if err != nil {
		t.Fatalf("Put() error = %v", err)
	}
	if err := first.Tag("demo/app", "v2", descriptor); err != nil {
		t.Fatalf("Tag() error = %v", err)
	}

	second, err := NewStore(root)
	if err != nil {
		t.Fatalf("reopen NewStore() error = %v", err)
	}
	if !second.Has(descriptor.Digest) {
		t.Fatal("blob did not survive a reopen")
	}
	resolved, err := second.ResolveDescriptor("demo/app", "v2")
	if err != nil {
		t.Fatalf("ResolveDescriptor() after reopen = %v", err)
	}
	if resolved.Digest != descriptor.Digest {
		t.Fatalf("tag did not survive a reopen: %s vs %s", resolved.Digest, descriptor.Digest)
	}
	if mediaType, err := second.readMediaType(second.mustBlobPath(resolved.Digest)); err != nil {
		t.Fatalf("readMediaType error = %v", err)
	} else if mediaType != oci.MediaTypeOCIManifest {
		t.Fatalf("media type did not survive a reopen: %q", mediaType)
	}
}

func TestBlobWithoutMediaTypeDefaultsToOctetStream(t *testing.T) {
	store := newTestStore(t)
	content := []byte("untyped")
	descriptor, err := store.Put("", content)
	if err != nil {
		t.Fatalf("Put() error = %v", err)
	}
	stat, err := store.Stat(descriptor.Digest)
	if err != nil {
		t.Fatalf("Stat() error = %v", err)
	}
	if stat.MediaType != oci.MediaTypeOctetStream {
		t.Fatalf("media type = %q, want %q", stat.MediaType, oci.MediaTypeOctetStream)
	}
}

func TestStoreIsSafeForConcurrentUse(t *testing.T) {
	store := newTestStore(t)
	var wg sync.WaitGroup
	for worker := 0; worker < 8; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			for i := 0; i < 40; i++ {
				content := []byte{byte(worker), byte(i)}
				descriptor, err := store.Put(oci.MediaTypeOCILayer, content)
				if err != nil {
					t.Errorf("Put() error = %v", err)
					return
				}
				store.Has(descriptor.Digest)
				store.Size(descriptor.Digest)
				store.Stat(descriptor.Digest)
				reader, err := store.Open(descriptor.Digest)
				if err != nil {
					t.Errorf("Open() error = %v", err)
					return
				}
				// Close immediately: on Windows an unclosed handle blocks the
				// temp directory cleanup.
				reader.Close()
				if err := store.Tag("demo/app", "tag-"+strconvItoa(worker), descriptor); err != nil {
					t.Errorf("Tag() error = %v", err)
					return
				}
				store.SortedTags()
			}
		}(worker)
	}
	wg.Wait()
	if len(store.Tags()) != 8 {
		t.Fatalf("stored %d tags, want 8", len(store.Tags()))
	}
}

// ConcurrentWritesOfOneDigestWhileItIsBeingRead covers a defect this store had.
// One goroutine writes a digest while another reads it back to re-verify it,
// which is exactly the importer's "the blob is already here, verify it instead
// of downloading it again" path. On Windows the write places the file with a
// rename, and a rename cannot proceed while any handle to the destination is
// open, so the reader used to fail with a sharing violation and the whole pull
// failed even though the content was valid and already present.
//
// The window is far too narrow to reproduce reliably by timing, so the invariant
// that removes it is asserted directly: while a reader holds the blob open, a
// writer of that same digest waits instead of renaming onto it.
func TestConcurrentWriteAndReadOfOneDigest(t *testing.T) {
	store := newTestStore(t)
	content := bytes.Repeat([]byte("layer-bytes"), 512)
	digest := oci.DigestOf(content)

	// Store it once so the reader has something to open.
	if _, err := store.PutVerified(oci.MediaTypeOCILayer, content, digest); err != nil {
		t.Fatalf("PutVerified() error = %v", err)
	}

	reader, err := store.Open(digest)
	if err != nil {
		t.Fatalf("Open() error = %v", err)
	}

	writing := make(chan error, 1)
	go func() {
		_, writeErr := store.PutVerified(oci.MediaTypeOCILayer, content, digest)
		writing <- writeErr
	}()

	select {
	case writeErr := <-writing:
		reader.Close()
		t.Fatalf("a write of an open blob completed immediately (err=%v); placement is not serialised against readers", writeErr)
	case <-time.After(300 * time.Millisecond):
		// Expected: the writer is waiting for the reader to close.
	}

	if err := reader.Close(); err != nil {
		t.Fatalf("Close() error = %v", err)
	}
	select {
	case writeErr := <-writing:
		if writeErr != nil {
			t.Fatalf("PutVerified() error after the reader closed = %v", writeErr)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the write never completed after the reader closed")
	}

	// The blob must still be intact and verified.
	got, err := store.ReadAll(digest, true)
	if err != nil {
		t.Fatalf("final ReadAll() error = %v", err)
	}
	if !bytes.Equal(got, content) {
		t.Fatalf("ReadAll() returned %d bytes, want %d", len(got), len(content))
	}
	if !store.Has(digest) {
		t.Fatal("the digest is not present after concurrent writes")
	}
}

func strconvItoa(v int) string {
	if v == 0 {
		return "0"
	}
	digits := ""
	for v > 0 {
		digits = string(rune('0'+v%10)) + digits
		v /= 10
	}
	return digits
}
