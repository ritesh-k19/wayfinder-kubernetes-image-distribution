// Package content implements a local, content-addressed blob store for OCI
// content.
//
// Every blob is stored under its sha256 digest, and every write is verified
// against that digest before it becomes visible. A blob whose bytes do not
// hash to the digest it claims is rejected, so the store can never hand a
// container runtime content that fails verification.
//
// The store is stdlib-only and filesystem-backed. It is intended for a local
// proof of concept, not as a production content store: it keeps a small tag
// index in memory and on disk, and it does not implement garbage collection.
package content

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"wayfinder/internal/oci"
)

// ErrNotFound is returned when a digest is not present in the store.
var ErrNotFound = errors.New("blob not found in content store")

// ErrDigestMismatch is returned when content does not match the digest it was
// offered under. It is a hard failure: the content is not stored.
var ErrDigestMismatch = errors.New("content does not match the expected digest")

const (
	blobsDirName  = "blobs"
	tagsFileName  = "tags.json"
	mediaTypeFile = ".mediatype"
)

// tagEntry is one row of the persisted tag index.
type tagEntry struct {
	Repository string         `json:"repository"`
	Tag        string         `json:"tag"`
	Descriptor oci.Descriptor `json:"descriptor"`
}

// Store is a filesystem-backed content-addressed blob store.
type Store struct {
	root string

	mu   sync.RWMutex
	tags map[string]oci.Descriptor // keyed by "repository:tag"

	// blobMu serialises access to blob files on disk, in both directions.
	//
	// Blob writes are content addressed, so two writers of the same digest
	// produce byte-identical content and cannot disagree about it. They can
	// still race on the filesystem: both build a temporary file and both try to
	// move it onto the same destination. The loser of that race gets an error
	// from the rename, and on Windows it then reaches the copy fallback, which
	// fails because the winner still holds the destination open.
	//
	// Readers must take it too, for a Windows-specific reason: renaming onto a
	// path fails while any handle to that path is open, so a reader holding an
	// open handle would otherwise make a concurrent writer fail. Taking this as
	// a read/write lock rather than a plain mutex means many readers proceed
	// together and only placement is exclusive.
	//
	// A separate lock is used from mu because tag updates must stay readable
	// while a large blob is being written.
	blobMu sync.RWMutex
}

// NewStore opens or creates a store rooted at root. An existing store is
// reused, including its tag index.
func NewStore(root string) (*Store, error) {
	if strings.TrimSpace(root) == "" {
		return nil, fmt.Errorf("content store root is required")
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("resolve content store root: %w", err)
	}
	blobs := filepath.Join(absRoot, blobsDirName)
	if err := os.MkdirAll(filepath.Join(blobs, oci.DigestAlgorithmSHA256), 0o755); err != nil {
		return nil, fmt.Errorf("create content store blobs directory: %w", err)
	}
	store := &Store{root: absRoot, tags: make(map[string]oci.Descriptor)}
	if err := store.loadTags(); err != nil {
		return nil, err
	}
	return store, nil
}

// Root returns the absolute directory backing the store.
func (s *Store) Root() string { return s.root }

// blobPath returns the on-disk path of a blob.
func (s *Store) blobPath(digest oci.Digest) (string, error) {
	parsed, err := oci.ParseDigest(string(digest))
	if err != nil {
		return "", err
	}
	return filepath.Join(s.root, blobsDirName, parsed.Algorithm(), parsed.Encoded()), nil
}

// Put stores content under the digest of its own bytes and returns the
// resulting descriptor. mediaType is recorded alongside the blob so the
// registry can return an accurate Content-Type.
func (s *Store) Put(mediaType string, content []byte) (oci.Descriptor, error) {
	return s.PutVerified(mediaType, content, oci.DigestOf(content))
}

// PutVerified stores content only if it hashes to expectedDigest. A mismatch
// returns ErrDigestMismatch and nothing is written.
func (s *Store) PutVerified(mediaType string, content []byte, expectedDigest oci.Digest) (oci.Descriptor, error) {
	if _, err := oci.ParseDigest(string(expectedDigest)); err != nil {
		return oci.Descriptor{}, fmt.Errorf("expected digest: %w", err)
	}
	actual := oci.DigestOf(content)
	if actual != expectedDigest {
		return oci.Descriptor{}, fmt.Errorf("%w: expected %s, computed %s", ErrDigestMismatch, expectedDigest, actual)
	}
	return s.write(mediaType, expectedDigest, content)
}

// PutReader streams content into the store, computing its digest, and returns
// the resulting descriptor. Nothing is retained in memory.
func (s *Store) PutReader(mediaType string, reader io.Reader) (oci.Descriptor, error) {
	// Buffer to a temporary file so large layers do not have to be held in
	// memory, then hash and move it into place.
	temporary, err := os.CreateTemp(s.root, "put-*.tmp")
	if err != nil {
		return oci.Descriptor{}, fmt.Errorf("create temporary file: %w", err)
	}
	temporaryName := temporary.Name()
	defer os.Remove(temporaryName)

	written, err := io.Copy(temporary, reader)
	if err != nil {
		temporary.Close()
		return oci.Descriptor{}, fmt.Errorf("copy content: %w", err)
	}
	if err := temporary.Close(); err != nil {
		return oci.Descriptor{}, fmt.Errorf("close temporary file: %w", err)
	}

	// Hash the temporary file in place.
	hashed, err := os.Open(temporaryName)
	if err != nil {
		return oci.Descriptor{}, fmt.Errorf("reopen temporary file: %w", err)
	}
	digest, size, hashErr := oci.DigestFromReader(hashed)
	closeErr := hashed.Close()
	if hashErr != nil {
		return oci.Descriptor{}, hashErr
	}
	if closeErr != nil {
		return oci.Descriptor{}, fmt.Errorf("close temporary file: %w", closeErr)
	}
	if size != written {
		return oci.Descriptor{}, fmt.Errorf("streamed %d bytes but hashed %d", written, size)
	}
	return s.writeFile(mediaType, digest, temporaryName)
}

// Has reports whether a blob is present.
func (s *Store) Has(digest oci.Digest) bool {
	if _, err := s.blobPath(digest); err != nil {
		return false
	}
	s.blobMu.RLock()
	defer s.blobMu.RUnlock()
	info, err := os.Stat(s.mustBlobPath(digest))
	return err == nil && info.Mode().IsRegular()
}

// Size returns the byte length of a stored blob.
func (s *Store) Size(digest oci.Digest) (int64, error) {
	s.blobMu.RLock()
	defer s.blobMu.RUnlock()
	info, err := os.Stat(s.mustBlobPath(digest))
	if err != nil {
		if os.IsNotExist(err) {
			return 0, fmt.Errorf("%w: %s", ErrNotFound, digest)
		}
		return 0, fmt.Errorf("stat blob %s: %w", digest, err)
	}
	return info.Size(), nil
}

// Stat returns the stored descriptor for a blob, including its recorded media
// type and size.
func (s *Store) Stat(digest oci.Digest) (oci.Descriptor, error) {
	path, err := s.blobPath(digest)
	if err != nil {
		return oci.Descriptor{}, err
	}
	s.blobMu.RLock()
	defer s.blobMu.RUnlock()
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return oci.Descriptor{}, fmt.Errorf("%w: %s", ErrNotFound, digest)
		}
		return oci.Descriptor{}, fmt.Errorf("stat blob %s: %w", digest, err)
	}
	mediaType, err := s.readMediaType(path)
	if err != nil {
		return oci.Descriptor{}, err
	}
	if mediaType == "" {
		mediaType = oci.MediaTypeOctetStream
	}
	return oci.Descriptor{MediaType: mediaType, Digest: digest, Size: info.Size()}, nil
}

// Open returns a reader over a stored blob. The caller closes it. A digest that
// is not present yields ErrNotFound.
//
// The read lock is held for the lifetime of the returned reader rather than only
// for the open, because a concurrent write of the same digest replaces the file
// by rename, and on Windows that rename cannot proceed while this handle is open.
// Holding the lock until Close is what makes "a peer is serving this blob" and
// "a peer is storing this blob" unable to collide. Callers must therefore close
// the reader promptly.
func (s *Store) Open(digest oci.Digest) (io.ReadCloser, error) {
	path, err := s.blobPath(digest)
	if err != nil {
		return nil, err
	}
	s.blobMu.RLock()
	file, err := os.Open(path)
	if err != nil {
		s.blobMu.RUnlock()
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, digest)
		}
		return nil, fmt.Errorf("open blob %s: %w", digest, err)
	}
	return &lockedBlob{file: file, store: s}, nil
}

// lockedBlob releases the store's read lock when closed.
type lockedBlob struct {
	file     *os.File
	store    *Store
	released bool
}

func (b *lockedBlob) Read(p []byte) (int, error) { return b.file.Read(p) }

func (b *lockedBlob) Close() error {
	err := b.file.Close()
	if !b.released {
		b.released = true
		b.store.blobMu.RUnlock()
	}
	return err
}

// ReadAll returns the full bytes of a stored blob and verifies them against the
// digest. Verification on read is optional because it costs a full re-hash, but
// it is the check that proves the bytes on disk still match the address.
func (s *Store) ReadAll(digest oci.Digest, verify bool) ([]byte, error) {
	reader, err := s.Open(digest)
	if err != nil {
		return nil, err
	}
	defer reader.Close()
	content, err := io.ReadAll(reader)
	if err != nil {
		return nil, fmt.Errorf("read blob %s: %w", digest, err)
	}
	if verify {
		if err := digest.Verify(content); err != nil {
			// Wrap ErrDigestMismatch so that a caller can detect verification
			// failure the same way whether it happened on write or on read.
			return nil, fmt.Errorf("stored blob %s is corrupt: %w: %v", digest, ErrDigestMismatch, err)
		}
	}
	return content, nil
}

// Tag binds a repository tag to a descriptor. The referenced blob must already
// exist.
func (s *Store) Tag(repository, tag string, descriptor oci.Descriptor) error {
	if err := validateTagKey(repository, tag); err != nil {
		return err
	}
	if !s.Has(descriptor.Digest) {
		return fmt.Errorf("cannot tag %s:%s: %w", repository, tag, ErrNotFound)
	}
	if err := s.persistTags(func(tags map[string]oci.Descriptor) {
		tags[tagKey(repository, tag)] = descriptor
	}); err != nil {
		return err
	}
	return nil
}

// ResolveDescriptor returns the descriptor for a tag or a digest within a
// repository. A digest reference is validated but, in this local store, a blob
// is global rather than namespaced per repository, matching the behaviour of a
// content-addressed store: the digest is the authority.
func (s *Store) ResolveDescriptor(repository, reference string) (oci.Descriptor, error) {
	if strings.HasPrefix(reference, oci.DigestAlgorithmSHA256+":") {
		digest, err := oci.ParseDigest(reference)
		if err != nil {
			return oci.Descriptor{}, err
		}
		return s.Stat(digest)
	}
	if reference == "" {
		return oci.Descriptor{}, fmt.Errorf("reference is empty")
	}
	s.mu.RLock()
	descriptor, ok := s.tags[tagKey(repository, reference)]
	s.mu.RUnlock()
	if !ok {
		return oci.Descriptor{}, fmt.Errorf("%w: %s:%s", ErrNotFound, repository, reference)
	}
	return descriptor, nil
}

// Tags returns a copy of the tag index, sorted by key.
func (s *Store) Tags() map[string]oci.Descriptor {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]oci.Descriptor, len(s.tags))
	for key, descriptor := range s.tags {
		out[key] = descriptor
	}
	return out
}

// SortedTags returns the tag index as sorted "repository:tag" keys.
func (s *Store) SortedTags() []string {
	tags := s.Tags()
	keys := make([]string, 0, len(tags))
	for key := range tags {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func tagKey(repository, tag string) string { return repository + ":" + tag }

func validateTagKey(repository, tag string) error {
	if strings.TrimSpace(repository) == "" {
		return fmt.Errorf("repository is required to tag content")
	}
	if strings.TrimSpace(tag) == "" {
		return fmt.Errorf("tag is required to tag content")
	}
	return nil
}

// write stores an in-memory blob.
func (s *Store) write(mediaType string, digest oci.Digest, content []byte) (oci.Descriptor, error) {
	path, err := s.blobPath(digest)
	if err != nil {
		return oci.Descriptor{}, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return oci.Descriptor{}, fmt.Errorf("create blob directory: %w", err)
	}
	s.blobMu.Lock()
	defer s.blobMu.Unlock()
	if err := writeFileAtomic(path, content); err != nil {
		return oci.Descriptor{}, err
	}
	if err := s.writeMediaType(path, mediaType); err != nil {
		return oci.Descriptor{}, err
	}
	return oci.Descriptor{MediaType: mediaType, Digest: digest, Size: int64(len(content))}, nil
}

// writeFile moves an already-hashed temporary file into the store.
func (s *Store) writeFile(mediaType string, digest oci.Digest, source string) (oci.Descriptor, error) {
	path, err := s.blobPath(digest)
	if err != nil {
		return oci.Descriptor{}, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return oci.Descriptor{}, fmt.Errorf("create blob directory: %w", err)
	}
	info, err := os.Stat(source)
	if err != nil {
		return oci.Descriptor{}, fmt.Errorf("stat temporary file: %w", err)
	}

	s.blobMu.Lock()
	defer s.blobMu.Unlock()

	if err := os.Rename(source, path); err != nil {
		// Either the rename crossed a filesystem boundary, or the destination
		// already exists. Because blobs are content addressed, an existing
		// destination already holds these exact bytes, so that is a success
		// rather than a conflict.
		if _, statErr := os.Stat(path); statErr == nil {
			_ = os.Remove(source)
		} else if copyErr := copyFile(source, path); copyErr != nil {
			return oci.Descriptor{}, fmt.Errorf("move blob into place: %w (copy fallback: %v)", err, copyErr)
		}
	}
	if err := s.writeMediaType(path, mediaType); err != nil {
		return oci.Descriptor{}, err
	}
	return oci.Descriptor{MediaType: mediaType, Digest: digest, Size: info.Size()}, nil
}

func (s *Store) mustBlobPath(digest oci.Digest) string {
	path, err := s.blobPath(digest)
	if err != nil {
		return filepath.Join(s.root, blobsDirName, "invalid")
	}
	return path
}

func (s *Store) writeMediaType(blobPath, mediaType string) error {
	if mediaType == "" {
		// A blob stored without a media type is served as octet-stream.
		_ = os.Remove(blobPath + mediaTypeFile)
		return nil
	}
	return writeFileAtomic(blobPath+mediaTypeFile, []byte(mediaType))
}

func (s *Store) readMediaType(blobPath string) (string, error) {
	raw, err := os.ReadFile(blobPath + mediaTypeFile)
	if err != nil {
		if os.IsNotExist(err) {
			return "", nil
		}
		return "", fmt.Errorf("read media type: %w", err)
	}
	return strings.TrimSpace(string(raw)), nil
}

func (s *Store) tagsPath() string { return filepath.Join(s.root, tagsFileName) }

func (s *Store) loadTags() error {
	raw, err := os.ReadFile(s.tagsPath())
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("read tag index: %w", err)
	}
	if len(raw) == 0 {
		return nil
	}
	var entries []tagEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		return fmt.Errorf("parse tag index: %w", err)
	}
	for _, entry := range entries {
		s.tags[tagKey(entry.Repository, entry.Tag)] = entry.Descriptor
	}
	return nil
}

// persistTags applies mutate to a copy of the tag index and writes it back.
func (s *Store) persistTags(mutate func(map[string]oci.Descriptor)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := make(map[string]oci.Descriptor, len(s.tags)+1)
	for key, descriptor := range s.tags {
		next[key] = descriptor
	}
	mutate(next)

	keys := make([]string, 0, len(next))
	for key := range next {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	entries := make([]tagEntry, 0, len(keys))
	for _, key := range keys {
		repository, tag, _ := strings.Cut(key, ":")
		entries = append(entries, tagEntry{Repository: repository, Tag: tag, Descriptor: next[key]})
	}
	encoded, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return fmt.Errorf("encode tag index: %w", err)
	}
	if err := writeFileAtomic(s.tagsPath(), encoded); err != nil {
		return fmt.Errorf("write tag index: %w", err)
	}
	s.tags = next
	return nil
}

func writeFileAtomic(path string, content []byte) error {
	directory := filepath.Dir(path)
	temporary, err := os.CreateTemp(directory, ".tmp-*")
	if err != nil {
		return fmt.Errorf("create temporary file: %w", err)
	}
	name := temporary.Name()
	if _, err := temporary.Write(content); err != nil {
		temporary.Close()
		os.Remove(name)
		return fmt.Errorf("write temporary file: %w", err)
	}
	if err := temporary.Close(); err != nil {
		os.Remove(name)
		return fmt.Errorf("close temporary file: %w", err)
	}
	if err := os.Rename(name, path); err != nil {
		// On Windows a rename onto an existing file fails while any other handle
		// to that file is open, which happens transiently whenever a blob or a
		// media-type sidecar is being read. Because every write here means
		// "place these exact bytes at this path", a destination that already
		// holds the intended content means the write already took effect.
		if existing, readErr := os.ReadFile(path); readErr == nil && bytes.Equal(existing, content) {
			os.Remove(name)
			return nil
		}
		// The destination holds something else, or cannot be read. Replace it
		// explicitly and retry once before giving up.
		if removeErr := os.Remove(path); removeErr != nil && !os.IsNotExist(removeErr) {
			os.Remove(name)
			return fmt.Errorf("move file into place: %w (could not replace %s: %v)", err, path, removeErr)
		}
		if retryErr := os.Rename(name, path); retryErr != nil {
			os.Remove(name)
			return fmt.Errorf("move file into place: %w (retry failed: %v)", err, retryErr)
		}
	}
	return nil
}

func copyFile(source, destination string) error {
	in, err := os.Open(source)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(destination)
	if err != nil {
		return err
	}
	defer out.Close()
	_, err = io.Copy(out, in)
	return err
}
