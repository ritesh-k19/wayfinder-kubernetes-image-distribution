// Package registry implements the pull side of the OCI Distribution
// specification as an HTTP handler.
//
// It is deliberately read-only. It serves the API version probe, manifests, and
// blobs from a local content store. Push, delete, catalog, and tag listing are
// not implemented, and authentication is not implemented; a distribution
// endpoint that needs auth must be placed behind something that provides it.
//
// Only single-platform manifests are served. An image index is detected and
// reported as unsupported rather than being served as if it were a manifest,
// because handing a runtime the wrong document type would fail in a confusing
// way.
package registry

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"wayfinder/internal/oci"
	"wayfinder/internal/oci/content"
)

// API version header advertised on every response, as the distribution
// specification requires.
const (
	// APIVersionHeader names the distribution API version header.
	APIVersionHeader = "Docker-Distribution-API-Version"
	// APIVersion is the version this handler implements.
	APIVersion = "registry/2.0"
	// ContentDigestHeader carries the digest of the returned manifest or blob.
	ContentDigestHeader = "Docker-Content-Digest"
	// SchemaVersionHeader is the legacy schema 1 header. Wayfinder never emits
	// schema 1, and sending it would make some clients expect a v1 manifest.
	SchemaVersionHeader = "Docker-Distribution-SchemaVersion"
)

// Error codes from the distribution specification.
const (
	codeBlobUnknown         = "BLOB_UNKNOWN"
	codeManifestUnknown     = "MANIFEST_UNKNOWN"
	codeNameUnknown         = "NAME_UNKNOWN"
	codeNameInvalid         = "NAME_INVALID"
	codeDigestInvalid       = "DIGEST_INVALID"
	codeUnsupported         = "UNSUPPORTED"
	codeManifestInvalid     = "MANIFEST_INVALID"
	codeManifestBlobUnknown = "MANIFEST_BLOB_UNKNOWN"
)

// Handler serves OCI Distribution pull requests from a content store.
type Handler struct {
	store  *content.Store
	logger *slog.Logger
}

// NewHandler creates a registry handler backed by store.
func NewHandler(store *content.Store, logger *slog.Logger) (*Handler, error) {
	if store == nil {
		return nil, errors.New("registry requires a content store")
	}
	if logger == nil {
		logger = slog.New(slog.NewJSONHandler(io.Discard, nil))
	}
	return &Handler{store: store, logger: logger}, nil
}

// Store exposes the backing content store.
func (h *Handler) Store() *content.Store { return h.store }

// errorBody is the OCI error response document.
type errorBody struct {
	Errors []errorDetail `json:"errors"`
}

type errorDetail struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

func writeError(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set(APIVersionHeader, APIVersion)
	w.WriteHeader(status)
	body := errorBody{Errors: []errorDetail{{Code: code, Message: message}}}
	if err := json.NewEncoder(w).Encode(body); err != nil {
		slog.Debug("failed to write registry error body", "error", err)
	}
	_ = r
}

// ServeHTTP routes the supported endpoints.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set(APIVersionHeader, APIVersion)

	// containerd and docker clients both probe the version endpoint before any
	// real work. A 200 here is what makes them treat the endpoint as a registry.
	if r.URL.Path == "/v2" || r.URL.Path == "/v2/" {
		h.handleAPIVersion(w, r)
		return
	}
	if !strings.HasPrefix(r.URL.Path, "/v2/") {
		writeError(w, r, http.StatusNotFound, codeNameUnknown, "requests must be under /v2/")
		return
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeError(w, r, http.StatusMethodNotAllowed, codeUnsupported,
			fmt.Sprintf("method %s is not supported; this endpoint is read-only", r.Method))
		return
	}

	rest := strings.TrimPrefix(r.URL.Path, "/v2/")
	switch {
	case strings.Contains(rest, "/manifests/"):
		h.handleManifest(w, r, rest)
	case strings.Contains(rest, "/blobs/"):
		h.handleBlob(w, r, rest)
	default:
		writeError(w, r, http.StatusNotFound, codeNameUnknown,
			"unsupported path; expected /v2/<name>/manifests/<reference> or /v2/<name>/blobs/<digest>")
	}
}

func (h *Handler) handleAPIVersion(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		writeError(w, r, http.StatusMethodNotAllowed, codeUnsupported, "method not supported")
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	// The body is not part of the specification; an empty object keeps clients
	// that parse it happy.
	_, _ = w.Write([]byte("{}\n"))
}

// splitRequestPath splits "<name>/manifests/<reference>" or
// "<name>/blobs/<digest>" into its parts. The name may contain slashes, so the
// split anchors on the last occurrence of the separator keyword.
func splitRequestPath(rest, keyword string) (name string, reference string, ok bool) {
	marker := "/" + keyword + "/"
	index := strings.LastIndex(rest, marker)
	if index < 0 {
		return "", "", false
	}
	return rest[:index], rest[index+len(marker):], true
}

func (h *Handler) handleManifest(w http.ResponseWriter, r *http.Request, rest string) {
	name, reference, ok := splitRequestPath(rest, "manifests")
	if !ok || name == "" || reference == "" {
		writeError(w, r, http.StatusNotFound, codeNameInvalid, "malformed manifest path")
		return
	}
	descriptor, err := h.store.ResolveDescriptor(name, reference)
	if err != nil {
		h.logger.Debug("manifest not found", "name", name, "reference", reference, "error", err)
		writeError(w, r, http.StatusNotFound, codeManifestUnknown,
			fmt.Sprintf("manifest %s:%s is not present in the local content store", name, reference))
		return
	}
	// From here on the reference resolved to real content, so a failure means
	// the content is not a servable manifest rather than that it is missing.
	if oci.IsIndexMediaType(descriptor.MediaType) {
		h.logger.Debug("index requested as a manifest", "digest", descriptor.Digest)
		writeError(w, r, http.StatusBadRequest, codeManifestInvalid,
			"multi-platform image indexes are not supported by this registry yet")
		return
	}
	body, err := h.store.ReadAll(descriptor.Digest, true)
	if err != nil {
		// The bytes no longer match their own address, which is a local
		// integrity failure rather than anything the client asked for wrongly.
		h.logger.Error("stored manifest failed verification", "digest", descriptor.Digest, "error", err)
		writeError(w, r, http.StatusInternalServerError, codeManifestInvalid,
			"stored manifest failed digest verification")
		return
	}
	if _, err := oci.ParseAndVerifyManifest(body, descriptor.Digest); err != nil {
		// The reference resolved, but what it points at is not a manifest. Per
		// the distribution spec that is a 400 MANIFEST_INVALID, so a client
		// falls back to the next mirror instead of treating us as broken.
		h.logger.Debug("content under a manifest reference is not a manifest",
			"digest", descriptor.Digest, "mediaType", descriptor.MediaType, "error", err)
		writeError(w, r, http.StatusBadRequest, codeManifestInvalid,
			"stored content is not a valid single-platform manifest")
		return
	}

	mediaType := descriptor.MediaType
	if mediaType == "" || mediaType == oci.MediaTypeOctetStream {
		mediaType = oci.MediaTypeOCIManifest
	}
	h.writeBlob(w, r, mediaType, descriptor.Digest, body)
}

func (h *Handler) handleBlob(w http.ResponseWriter, r *http.Request, rest string) {
	name, reference, ok := splitRequestPath(rest, "blobs")
	if !ok || reference == "" {
		writeError(w, r, http.StatusNotFound, codeNameInvalid, "malformed blob path")
		return
	}
	digest, err := oci.ParseDigest(reference)
	if err != nil {
		writeError(w, r, http.StatusBadRequest, codeDigestInvalid,
			fmt.Sprintf("blob reference %q is not a valid digest", reference))
		return
	}
	descriptor, err := h.store.Stat(digest)
	if err != nil {
		if errors.Is(err, content.ErrNotFound) {
			h.logger.Debug("blob not found", "name", name, "digest", digest, "error", err)
			writeError(w, r, http.StatusNotFound, codeBlobUnknown,
				fmt.Sprintf("blob %s is not present in the local content store", digest))
			return
		}
		writeError(w, r, http.StatusInternalServerError, codeBlobUnknown, "failed to open blob")
		return
	}
	reader, err := h.store.Open(digest)
	if err != nil {
		writeError(w, r, http.StatusInternalServerError, codeBlobUnknown, "failed to open blob")
		return
	}
	defer reader.Close()

	mediaType := descriptor.MediaType
	if mediaType == "" || mediaType == oci.MediaTypeOCIManifest {
		// A blob GET for a config or layer should not claim to be a manifest.
		mediaType = oci.MediaTypeOctetStream
	}
	w.Header().Set("Content-Type", mediaType)
	w.Header().Set("Content-Length", strconv.FormatInt(descriptor.Size, 10))
	w.Header().Set(ContentDigestHeader, digest.String())
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	if _, err := io.Copy(w, reader); err != nil {
		// The status line is already sent, so the failure can only be logged.
		h.logger.Warn("blob transfer interrupted", "digest", digest, "error", err)
		return
	}
	h.logServed(r, "blob", digest, descriptor.Size)
}

func (h *Handler) writeBlob(w http.ResponseWriter, r *http.Request, mediaType string, digest oci.Digest, body []byte) {
	w.Header().Set("Content-Type", mediaType)
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.Header().Set(ContentDigestHeader, digest.String())
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	if _, err := w.Write(body); err != nil {
		h.logger.Warn("manifest transfer interrupted", "digest", digest, "error", err)
		return
	}
	h.logServed(r, "manifest", digest, int64(len(body)))
}

// logServed records one successful content transfer. It is emitted at debug
// level, so it only appears when the registry runs with -verbose. This is the
// evidence that a pull actually came through this endpoint rather than being
// served from a local containerd cache, which matters both when validating the
// containerd integration and when a later peer-selection stage needs to show
// which peer supplied a blob.
func (h *Handler) logServed(r *http.Request, kind string, digest oci.Digest, size int64) {
	h.logger.Debug("served content",
		"method", r.Method,
		"kind", kind,
		"path", r.URL.Path,
		"digest", digest.String(),
		"bytes", size)
}
