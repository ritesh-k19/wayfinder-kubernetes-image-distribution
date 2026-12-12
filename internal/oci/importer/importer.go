// Package importer copies an OCI or Docker schema v2 image out of an HTTP
// registry and into a Wayfinder content store.
//
// The importer is deliberately strict. A registry is an untrusted peer: it can
// return a body that does not match the descriptor it advertised, a manifest
// that references blobs it never sent, or an unbounded response. Every byte
// written to the store is therefore verified against the SHA-256 digest the
// descriptor declares, and nothing is trusted merely because an HTTP header or
// a status code said so.
//
// Nothing here duplicates the OCI implementation. References are parsed with
// oci.ParseReference, manifests with oci.ParseAndVerifyManifest, and storage with
// content.Store.PutVerified, so digest handling, manifest validation and
// content addressing behave identically to the rest of Wayfinder.
package importer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"wayfinder/internal/oci"
	"wayfinder/internal/oci/content"
)

// Errors returned by Import. Callers distinguish these with errors.Is; they are
// declared here rather than reusing content store errors so that a caller can
// tell "the upstream registry does not have this" from "the local store is
// broken" from "what the registry sent did not match its own descriptor".
var (
	// ErrNotFound means the upstream registry answered 404 for the manifest.
	ErrNotFound = errors.New("image not found in the upstream registry")

	// ErrDigestMismatch means a body did not hash to the digest its descriptor
	// declared. This is the error that stops corrupted or substituted content
	// from ever reaching the store.
	ErrDigestMismatch = errors.New("content does not match its declared digest")

	// ErrSizeMismatch means a body's length disagreed with the declared size.
	ErrSizeMismatch = errors.New("content length does not match its declared size")

	// ErrMalformedManifest means the manifest could not be parsed or failed
	// oci.Manifest validation.
	ErrMalformedManifest = errors.New("manifest is malformed")

	// ErrUnsupportedMediaType means the response was a multi-platform image
	// index. Wayfinder deliberately serves and imports single-platform
	// manifests only, matching internal/oci/registry.
	ErrUnsupportedMediaType = errors.New("multi-platform image indexes are not supported")

	// ErrTooLarge means a response exceeded the configured byte limit.
	ErrTooLarge = errors.New("response exceeds the configured size limit")

	// ErrInvalidSource means the registry host or scheme was unusable.
	ErrInvalidSource = errors.New("invalid registry source")
)

// Default size limits. A manifest is a small JSON document; a blob is bounded
// so a hostile or broken registry cannot exhaust the agent's memory.
const (
	DefaultMaxManifestBytes = 4 << 20   // 4 MiB
	DefaultMaxBlobBytes     = 512 << 20 // 512 MiB
	defaultRequestTimeout   = 60 * time.Second
)

// Source identifies an upstream registry. Scheme is normally http for a
// plaintext in-cluster mirror and https for a real registry.
type Source struct {
	Scheme string `json:"scheme"`
	Host   string `json:"host"`
}

// String renders the source as scheme://host.
func (s Source) String() string {
	scheme := s.Scheme
	if scheme == "" {
		scheme = "https"
	}
	return scheme + "://" + s.Host
}

// Validate reports whether the source can be turned into a base URL.
func (s Source) Validate() error {
	host := strings.TrimSpace(s.Host)
	if host == "" {
		return fmt.Errorf("%w: host is empty", ErrInvalidSource)
	}
	scheme := strings.TrimSpace(s.Scheme)
	if scheme == "" {
		scheme = "https"
	}
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("%w: scheme %q must be http or https", ErrInvalidSource, scheme)
	}
	// Reject anything that would make the host ambiguous in a URL, such as an
	// embedded path, credentials or whitespace.
	if strings.ContainsAny(host, " \t\n/?#@") {
		return fmt.Errorf("%w: host %q must be a bare host[:port]", ErrInvalidSource, host)
	}
	return nil
}

// Options tunes an Importer. The zero value is usable and selects the defaults.
type Options struct {
	// HTTPClient overrides the default client. Redirects stay enabled by
	// default because registries commonly redirect blob requests to object
	// storage; the client only ever follows http and https.
	HTTPClient *http.Client

	// MaxManifestBytes and MaxBlobBytes bound response bodies. Zero selects the
	// package defaults.
	MaxManifestBytes int64
	MaxBlobBytes     int64
}

// Importer pulls images into a content store.
type Importer struct {
	store            *content.Store
	client           *http.Client
	maxManifestBytes int64
	maxBlobBytes     int64
}

// Result describes a completed import.
type Result struct {
	// Reference is the reference as requested, after normalisation.
	Reference oci.Reference
	// Manifest is the descriptor of the stored manifest.
	Manifest oci.Descriptor
	// Config and Layers are the descriptors of the stored image content.
	Config oci.Descriptor
	Layers []oci.Descriptor
	// BytesFetched counts bytes actually downloaded. Blobs that were already
	// present are verified against their digest and not re-downloaded, so a
	// repeat import fetches nothing.
	BytesFetched int64
	// BlobsFetched and BlobsReused count config plus layers only; the manifest
	// is always fetched, because that is how a tag is resolved.
	BlobsFetched int
	BlobsReused  int
}

// New constructs an Importer writing into store.
func New(store *content.Store, opts Options) (*Importer, error) {
	if store == nil {
		return nil, errors.New("importer requires a content store")
	}
	client := opts.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: defaultRequestTimeout}
	}
	maxManifest := opts.MaxManifestBytes
	if maxManifest < 0 {
		return nil, fmt.Errorf("max manifest size must not be negative, got %d", maxManifest)
	}
	if maxManifest == 0 {
		maxManifest = DefaultMaxManifestBytes
	}
	maxBlob := opts.MaxBlobBytes
	if maxBlob < 0 {
		return nil, fmt.Errorf("max blob size must not be negative, got %d", maxBlob)
	}
	if maxBlob == 0 {
		maxBlob = DefaultMaxBlobBytes
	}
	if maxManifest > maxBlob {
		return nil, fmt.Errorf("max manifest size %d exceeds max blob size %d", maxManifest, maxBlob)
	}
	return &Importer{
		store:            store,
		client:           client,
		maxManifestBytes: maxManifest,
		maxBlobBytes:     maxBlob,
	}, nil
}

// Store exposes the underlying content store, mainly so a caller can build an
// availability index over the same store the importer writes to.
func (im *Importer) Store() *content.Store { return im.store }

// Import copies one image from source into the store and tags it.
//
// The order of operations matters: the manifest is fetched and verified first,
// then every blob it references is fetched and verified, and only then is the
// manifest itself stored and tagged. A failed import therefore never leaves a
// tag pointing at content that is not fully present.
func (im *Importer) Import(ctx context.Context, source Source, reference oci.Reference) (*Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := source.Validate(); err != nil {
		return nil, err
	}
	if reference.Repository == "" {
		return nil, fmt.Errorf("%w: reference has no repository", ErrInvalidSource)
	}

	// --- manifest ---------------------------------------------------------
	manifestBytes, manifestDigest, err := im.fetchManifest(ctx, source, reference)
	if err != nil {
		return nil, err
	}
	// Decide what the body claims to be before the authoritative parse, so a
	// multi-platform index is reported as unsupported rather than as malformed.
	// ParseAndVerifyManifest rejects an index media type, and the distinction
	// matters to a caller: unsupported is a "not now", malformed is a "bad
	// registry".
	if claimed, err := oci.UnmarshalManifest(manifestBytes); err == nil {
		if oci.IsIndexMediaType(claimed.MediaType) {
			return nil, fmt.Errorf("%w: %s is an image index", ErrUnsupportedMediaType, claimed.MediaType)
		}
	}

	// Authenticate the bytes before interpreting them.
	//
	// The digest is checked here, separately from parsing, so that "these bytes
	// are not the manifest that was asked for" is reported as a verification
	// failure rather than as a malformed document. The two are different events
	// and a caller acting on them will react differently: a digest mismatch means
	// the peer served the wrong thing, while a malformed manifest means the peer
	// served something that is not a manifest at all. Parsing unverified bytes
	// first would also mean interpreting attacker-chosen content.
	if err := manifestDigest.Verify(manifestBytes); err != nil {
		return nil, fmt.Errorf("%w: manifest %s: %v", ErrDigestMismatch, manifestDigest, err)
	}

	// ParseAndVerifyManifest then checks the schema version, the required
	// descriptors and the media types. It is the same function the registry
	// handler uses to validate what it serves.
	manifest, err := oci.ParseAndVerifyManifest(manifestBytes, manifestDigest)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrMalformedManifest, err)
	}
	if oci.IsIndexMediaType(manifest.MediaType) {
		return nil, fmt.Errorf("%w: %s is an image index", ErrUnsupportedMediaType, manifest.MediaType)
	}
	if !oci.IsManifestMediaType(manifest.MediaType) {
		return nil, fmt.Errorf("%w: %q is not a single-platform manifest", ErrMalformedManifest, manifest.MediaType)
	}

	result := &Result{Reference: reference}

	// --- config and layers ------------------------------------------------
	// The config is fetched first because a layer without its config is
	// unrunnable, so failing early keeps the store cleaner.
	fetched, wasFetched, err := im.fetchBlobIntoStore(ctx, source, reference.Repository, manifest.ConfigDescriptor())
	if err != nil {
		return nil, fmt.Errorf("import config for %s: %w", reference, err)
	}
	result.BytesFetched += fetched
	if wasFetched {
		result.BlobsFetched++
	} else {
		result.BlobsReused++
	}
	result.Config = manifest.ConfigDescriptor()

	for _, layer := range manifest.LayerDescriptors() {
		fetched, wasFetched, err := im.fetchBlobIntoStore(ctx, source, reference.Repository, layer)
		if err != nil {
			return nil, fmt.Errorf("import layer %s for %s: %w", layer.Digest, reference, err)
		}
		result.BytesFetched += fetched
		if wasFetched {
			result.BlobsFetched++
		} else {
			result.BlobsReused++
		}
		result.Layers = append(result.Layers, layer)
	}

	// --- manifest ---------------------------------------------------------
	// Stored last, so the tag below can only ever be created for content whose
	// blobs are already present and verified.
	manifestDescriptor := oci.Descriptor{
		MediaType: manifest.MediaType,
		Digest:    oci.DigestOf(manifestBytes),
		Size:      int64(len(manifestBytes)),
	}
	if _, err := im.store.PutVerified(manifestDescriptor.MediaType, manifestBytes, manifestDigest); err != nil {
		return nil, fmt.Errorf("store manifest for %s: %w", reference, err)
	}
	result.Manifest = manifestDescriptor

	// A digest-pinned import has no tag to record, and a bare digest reference
	// cannot be looked up through the tag index later. That is expected: the
	// content is still addressable by digest.
	if reference.Tag != "" {
		if err := im.store.Tag(reference.Repository, reference.Tag, manifestDescriptor); err != nil {
			return nil, fmt.Errorf("tag %s: %w", reference, err)
		}
	}
	return result, nil
}

// fetchManifest retrieves and authenticates the manifest bytes. It returns the
// bytes together with the digest they must match.
func (im *Importer) fetchManifest(ctx context.Context, source Source, reference oci.Reference) ([]byte, oci.Digest, error) {
	endpoint := manifestURL(source, reference)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, "", fmt.Errorf("create manifest request: %w", err)
	}
	// Only single-platform manifest types are advertised.
	//
	// The importer deliberately does not handle multi-platform indexes, and
	// telling a registry that we accept one makes it prefer one: for the great
	// majority of images, which are multi-architecture, requesting an index
	// guarantees a 400-style "unsupported" failure even though a perfectly good
	// linux/amd64 manifest exists behind the same tag. Asking only for manifests
	// makes a registry serve the platform manifest directly.
	//
	// Index detection is still performed below, because a registry is free to
	// answer with one regardless of what was requested, and reporting that
	// honestly is better than mis-parsing it as a manifest.
	request.Header.Set("Accept", strings.Join([]string{
		oci.MediaTypeOCIManifest,
		oci.MediaTypeDockerManifest,
	}, ", "))

	response, err := im.client.Do(request)
	if err != nil {
		return nil, "", fmt.Errorf("fetch manifest %s: %w", reference, err)
	}
	defer response.Body.Close()

	if response.StatusCode == http.StatusNotFound {
		return nil, "", fmt.Errorf("%w: %s", ErrNotFound, reference)
	}
	if response.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("fetch manifest %s: unexpected HTTP status %d", reference, response.StatusCode)
	}

	body, err := readLimited(response.Body, im.maxManifestBytes)
	if err != nil {
		return nil, "", fmt.Errorf("read manifest %s: %w", reference, err)
	}
	if len(body) == 0 {
		return nil, "", fmt.Errorf("%w: empty manifest body for %s", ErrMalformedManifest, reference)
	}

	// Decide which digest the body must match, strongest first:
	//   1. a digest-pinned reference, which the caller already committed to;
	//   2. the Docker-Content-Digest header, which is only trusted because the
	//      bytes are still verified against it below;
	//   3. the digest of the bytes themselves, for registries that omit the
	//      header on a tag lookup.
	var expected oci.Digest
	switch {
	case reference.IsDigest():
		expected = reference.Digest
	case strings.TrimSpace(response.Header.Get(contentDigestHeader)) != "":
		parsed, err := oci.ParseDigest(response.Header.Get(contentDigestHeader))
		if err != nil {
			return nil, "", fmt.Errorf("registry returned an unusable %s header: %w", contentDigestHeader, err)
		}
		expected = parsed
	default:
		expected = oci.DigestOf(body)
	}
	return body, expected, nil
}

// fetchBlobIntoStore downloads one blob unless it is already stored, verifies it
// against its descriptor, and writes it. An already-present blob is verified
// rather than re-downloaded, so a repeated import is cheap and cannot silently
// keep corrupted content.
//
// It reports whether bytes were actually downloaded, and how many.
func (im *Importer) fetchBlobIntoStore(ctx context.Context, source Source, repository string, descriptor oci.Descriptor) (downloaded int64, wasFetched bool, err error) {
	if descriptor.Digest.IsZero() {
		return 0, false, fmt.Errorf("%w: descriptor has no digest", ErrMalformedManifest)
	}
	if err := descriptor.Validate(); err != nil {
		return 0, false, fmt.Errorf("%w: %v", ErrMalformedManifest, err)
	}

	if im.store.Has(descriptor.Digest) {
		// Re-verify what is on disk instead of re-downloading. Corruption is
		// rare but the store is the thing peers will be asked to serve, so the
		// cheap check is worth doing.
		if _, err := im.store.ReadAll(descriptor.Digest, true); err != nil {
			if errors.Is(err, content.ErrDigestMismatch) {
				return 0, false, fmt.Errorf("%w: stored blob %s failed verification", ErrDigestMismatch, descriptor.Digest)
			}
			return 0, false, fmt.Errorf("verify stored blob %s: %w", descriptor.Digest, err)
		}
		return 0, false, nil
	}

	body, err := im.fetchBlob(ctx, source, repository, descriptor.Digest)
	if err != nil {
		return 0, false, err
	}

	// PutVerified is the single write path and it refuses a digest mismatch, so
	// no unverified byte can reach the store through this importer.
	if _, err := im.store.PutVerified(descriptor.MediaType, body, descriptor.Digest); err != nil {
		if errors.Is(err, content.ErrDigestMismatch) {
			return 0, false, fmt.Errorf("%w: %s", ErrDigestMismatch, descriptor.Digest)
		}
		return 0, false, fmt.Errorf("store blob %s: %w", descriptor.Digest, err)
	}
	// The declared size is part of the descriptor, so disagreeing with it is a
	// verification failure in its own right even though the digest already
	// matched. This should be unreachable, and is kept as a tripwire for
	// descriptor bugs rather than as a trust boundary.
	if stat, err := im.store.Stat(descriptor.Digest); err == nil && descriptor.Size > 0 && stat.Size != descriptor.Size {
		return 0, false, fmt.Errorf("%w: %s declared %d bytes, stored %d",
			ErrSizeMismatch, descriptor.Digest, descriptor.Size, stat.Size)
	}
	return int64(len(body)), true, nil
}

// fetchBlob downloads one blob body.
func (im *Importer) fetchBlob(ctx context.Context, source Source, repository string, digest oci.Digest) ([]byte, error) {
	endpoint := blobURL(source, repository, digest)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("create blob request: %w", err)
	}
	response, err := im.client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("fetch blob %s: %w", digest, err)
	}
	defer response.Body.Close()

	if response.StatusCode == http.StatusNotFound {
		return nil, fmt.Errorf("%w: blob %s", ErrNotFound, digest)
	}
	if response.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("fetch blob %s: unexpected HTTP status %d", digest, response.StatusCode)
	}

	body, err := readLimited(response.Body, im.maxBlobBytes)
	if err != nil {
		return nil, fmt.Errorf("read blob %s: %w", digest, err)
	}
	// Verify before anything else touches the bytes.
	if err := digest.Verify(body); err != nil {
		return nil, fmt.Errorf("%w: %s: %v", ErrDigestMismatch, digest, err)
	}
	return body, nil
}

// readLimited reads at most limit bytes and fails if the body is longer. It
// reads one byte past the limit so that hitting the limit exactly is accepted
// while exceeding it is reported.
func readLimited(reader io.Reader, limit int64) ([]byte, error) {
	if limit <= 0 {
		return nil, ErrTooLarge
	}
	body, err := io.ReadAll(io.LimitReader(reader, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, fmt.Errorf("%w: over %d bytes", ErrTooLarge, limit)
	}
	return body, nil
}

// contentDigestHeader is the registry header that carries the digest of the
// served body. It matches the constant in internal/oci/registry, repeated here
// so the importer does not have to import the serving package.
const contentDigestHeader = "Docker-Content-Digest"

// manifestURL builds the manifest endpoint. The repository is escaped per path
// segment so that a repository with slashes stays a single v2 name while any
// unusual characters cannot alter the request path.
func manifestURL(source Source, reference oci.Reference) string {
	scheme := source.Scheme
	if scheme == "" {
		scheme = "https"
	}
	return fmt.Sprintf("%s://%s/v2/%s/manifests/%s",
		scheme, source.Host, escapeRepository(reference.Repository), url.PathEscape(reference.ReferenceValue()))
}

func blobURL(source Source, repository string, digest oci.Digest) string {
	scheme := source.Scheme
	if scheme == "" {
		scheme = "https"
	}
	return fmt.Sprintf("%s://%s/v2/%s/blobs/%s",
		scheme, source.Host, escapeRepository(repository), url.PathEscape(digest.String()))
}

// escapeRepository escapes each path segment of a repository name while keeping
// the slashes that separate them.
func escapeRepository(repository string) string {
	segments := strings.Split(repository, "/")
	for i, segment := range segments {
		segments[i] = url.PathEscape(segment)
	}
	return strings.Join(segments, "/")
}
