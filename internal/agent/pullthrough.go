package agent

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"wayfinder/internal/oci"
	"wayfinder/internal/oci/content"
	"wayfinder/internal/oci/importer"
)

// ImageSource records where a served image actually came from. It exists so that a
// reader can tell a peer-to-peer pull apart from a registry fallback, which is
// the whole point of measuring whether Wayfinder is reducing registry
// dependence.
type ImageSource string

const (
	// SourceLocalContent means the image was already in this node's store and
	// needed no network transfer at all.
	SourceLocalContent ImageSource = "local_content"

	// SourceWayfinderPeer means the image was obtained from another Wayfinder
	// agent chosen by the existing scoring engine.
	SourceWayfinderPeer ImageSource = "wayfinder_peer"

	// SourceUpstreamRegistry means no peer could supply the image and the
	// configured upstream registry was used instead.
	SourceUpstreamRegistry ImageSource = "upstream_registry"
)

// PullThroughResult describes how one image came to be available locally.
type PullThroughResult struct {
	Reference string      `json:"reference"`
	Source    ImageSource `json:"source"`
	Obtained  bool        `json:"obtained"`
	Reason    string      `json:"reason,omitempty"`
	Pull      *PullResult `json:"pull,omitempty"`
	Fallback  *PullResult `json:"fallback,omitempty"`
	// SelectedPeer is set when the image came from a peer.
	SelectedPeer   string `json:"selected_peer,omitempty"`
	ManifestDigest string `json:"manifest_digest,omitempty"`
}

// pullThroughHandler serves this node's Wayfinder content store over the OCI
// distribution protocol and, when containerd asks for something that is not
// stored yet, obtains it first.
//
// This is the containerd integration point. It is deliberately a thin wrapper
// around the existing read-only OCI handler rather than a new implementation:
//
//   - the read path is still internal/oci/registry, byte for byte;
//   - the miss path calls the existing ImagePuller, which calls the existing
//     scoring engine to choose a peer and the existing importer to fetch and
//     verify content;
//   - the fallback path calls the same importer against the configured upstream
//     registry, which is the same code path used to seed the store initially.
//
// Nothing here ranks peers, verifies digests or stores blobs; those all remain in
// the components that already own them.
type pullThroughHandler struct {
	// local is the existing read-only OCI handler over the content store.
	local http.Handler
	store *content.Store
	// puller performs peer selection and verified fetch.
	puller *ImagePuller
	// importer and upstream back the registry fallback.
	importer *importer.Importer
	upstream importer.Source
	logger   *slog.Logger
	timeout  time.Duration

	// inflight collapses concurrent misses for the same reference onto a single
	// fetch. containerd can issue several requests for one image, and without
	// this each would start its own transfer.
	mu       sync.Mutex
	inflight map[string]*inflightFetch
}

type inflightFetch struct {
	done   chan struct{}
	result *PullThroughResult
}

// newPullThroughHandler wires the miss path onto the existing local handler.
func newPullThroughHandler(
	local http.Handler,
	store *content.Store,
	puller *ImagePuller,
	imp *importer.Importer,
	upstream importer.Source,
	timeout time.Duration,
	logger *slog.Logger,
) (*pullThroughHandler, error) {
	if local == nil {
		return nil, fmt.Errorf("pull-through requires a local OCI handler")
	}
	if store == nil {
		return nil, fmt.Errorf("pull-through requires a content store")
	}
	if puller == nil {
		return nil, fmt.Errorf("pull-through requires an image puller")
	}
	if imp == nil {
		return nil, fmt.Errorf("pull-through requires an importer")
	}
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}
	return &pullThroughHandler{
		local:    local,
		store:    store,
		puller:   puller,
		importer: imp,
		upstream: upstream,
		logger:   logger,
		timeout:  timeout,
		inflight: make(map[string]*inflightFetch),
	}, nil
}

// ServeHTTP answers an OCI distribution request.
//
// Only manifest reads are intercepted. containerd always resolves a manifest
// before it asks for any blob, and the availability catalog guarantees that a
// manifest is only advertised once its config and every layer are present, so
// handling the manifest is sufficient and leaves the large-blob path completely
// untouched: blobs stream straight through with no buffering and no capture.
func (h *pullThroughHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		h.local.ServeHTTP(w, r)
		return
	}
	reference, ok := manifestReferenceFromPath(r.URL.Path)
	if !ok {
		h.local.ServeHTTP(w, r)
		return
	}

	// Fast path: already stored.
	if h.serveLocal(w, r) {
		return
	}

	// A miss. Try to obtain the image, then answer for real.
	ctx, cancel := context.WithTimeout(r.Context(), h.timeout)
	defer cancel()

	result := h.obtain(ctx, reference)
	if !result.Obtained {
		// Nothing could supply it, and guessing here would be dishonest. The
		// OCI error the local handler already produced is the right answer, and
		// whatever mirror fallback containerd is configured with still applies.
		h.local.ServeHTTP(w, r)
		return
	}

	if h.serveLocal(w, r) {
		return
	}
	// The content was reported available but is not being served. Do not loop;
	// surface the OCI error so the failure is visible to containerd.
	h.local.ServeHTTP(w, r)
}

// serveLocal runs the existing OCI handler against a capturing writer and
// reports whether it answered successfully. A failed capture is discarded so the
// response can be produced again after the miss is resolved.
func (h *pullThroughHandler) serveLocal(w http.ResponseWriter, r *http.Request) bool {
	capture := &captureWriter{header: make(http.Header)}
	h.local.ServeHTTP(capture, r)
	if capture.status < 200 || capture.status >= 300 {
		return false
	}
	copyHeader(w.Header(), capture.header)
	w.WriteHeader(capture.status)
	if r.Method == http.MethodHead {
		return true
	}
	_, _ = w.Write(capture.body.Bytes())
	return true
}

// obtain makes the image available locally, preferring a Wayfinder peer and
// falling back to the upstream registry. Concurrent callers for the same
// reference share one attempt.
func (h *pullThroughHandler) obtain(ctx context.Context, reference string) *PullThroughResult {
	// A digest reference is resolved by content, not by a tag, so it cannot be
	// looked up in the tag index. Serve whatever is already stored and otherwise
	// let the local handler produce the OCI error.
	if strings.Contains(reference, "@") {
		return &PullThroughResult{
			Reference: reference,
			Source:    SourceLocalContent,
			Obtained:  h.store.Has(mustDigestOf(reference)),
			Reason:    "digest reference is resolved from local content only",
		}
	}

	// Already present and complete locally. Report it as such rather than
	// attributing it to whichever peer would have been chosen, which keeps the
	// reported source honest and avoids pointless work when several containerd
	// requests for one image race.
	if stored, err := h.storedReference(reference); err == nil && stored {
		return &PullThroughResult{
			Reference: reference,
			Source:    SourceLocalContent,
			Obtained:  true,
		}
	}

	h.mu.Lock()
	if pending, running := h.inflight[reference]; running {
		h.mu.Unlock()
		select {
		case <-pending.done:
			return pending.result
		case <-ctx.Done():
			return &PullThroughResult{Reference: reference, Reason: "timed out waiting for an in-flight fetch"}
		}
	}
	pending := &inflightFetch{done: make(chan struct{})}
	h.inflight[reference] = pending
	h.mu.Unlock()

	// Re-check after registering: a concurrent request may have just completed
	// this very fetch while this one was waiting for the lock.
	if stored, err := h.storedReference(reference); err == nil && stored {
		pending.result = &PullThroughResult{
			Reference: reference,
			Source:    SourceLocalContent,
			Obtained:  true,
		}
	} else {
		pending.result = h.fetch(ctx, reference)
	}

	h.mu.Lock()
	delete(h.inflight, reference)
	h.mu.Unlock()
	close(pending.done)

	return pending.result
}

// storedReference reports whether a tag reference already resolves to content
// that is completely present, using the same completeness rule the availability
// catalog advertises with.
func (h *pullThroughHandler) storedReference(reference string) (bool, error) {
	parsed, err := oci.ParseReference(reference)
	if err != nil {
		return false, err
	}
	descriptor, err := h.store.ResolveDescriptor(parsed.Repository, parsed.ReferenceValue())
	if err != nil {
		return false, err
	}
	manifestBytes, err := h.store.ReadAll(descriptor.Digest, true)
	if err != nil {
		return false, err
	}
	manifest, err := oci.ParseAndVerifyManifest(manifestBytes, descriptor.Digest)
	if err != nil {
		return false, err
	}
	if _, err := h.store.Stat(manifest.ConfigDescriptor().Digest); err != nil {
		return false, err
	}
	for _, layer := range manifest.LayerDescriptors() {
		if _, err := h.store.Stat(layer.Digest); err != nil {
			return false, err
		}
	}
	return true, nil
}

// fetch runs the real work: peers first, upstream registry second.
func (h *pullThroughHandler) fetch(ctx context.Context, reference string) *PullThroughResult {
	result := &PullThroughResult{Reference: reference}

	// 1. The existing selection engine plus the existing puller, which fetches by
	//    the digest the chosen peer advertised and verifies every blob.
	pull := h.puller.PullImage(ctx, reference)
	result.Pull = &pull
	if pull.Succeeded {
		result.Obtained = true
		result.Source = SourceWayfinderPeer
		result.SelectedPeer = strings.TrimPrefix(pull.Source, "peer:")
		result.ManifestDigest = pull.ManifestDigest
		h.log("image served from wayfinder peer",
			"image", reference,
			"image_source", string(SourceWayfinderPeer),
			"selected_peer", result.SelectedPeer,
			"manifest_digest", result.ManifestDigest,
			"attempts", len(pull.Attempts),
			"bytes", pull.TotalBytes)
		return result
	}

	// 2. No peer could supply it. Fall back to the configured upstream registry
	//    through the same importer that seeded the store, so a Wayfinder mirror
	//    still works when the peer network cannot help.
	if err := h.upstream.Validate(); err != nil {
		result.Reason = pull.Reason
		h.log("no source for image",
			"image", reference,
			"image_source", "none",
			"reason", result.Reason)
		return result
	}

	parsed, err := oci.ParseReference(reference)
	if err != nil {
		result.Reason = fmt.Sprintf("invalid reference: %v", err)
		return result
	}
	imported, err := h.importer.Import(ctx, h.upstream, parsed)
	if err != nil {
		result.Reason = fmt.Sprintf("peer distribution failed (%s); upstream registry fallback failed: %v",
			pull.Reason, err)
		h.log("image unavailable from peers and registry",
			"image", reference,
			"image_source", "none",
			"upstream", h.upstream.String(),
			"reason", result.Reason)
		return result
	}

	result.Obtained = true
	result.Source = SourceUpstreamRegistry
	result.ManifestDigest = imported.Manifest.Digest.String()
	result.Reason = pull.Reason
	h.log("image served from upstream registry after peer distribution failed",
		"image", reference,
		"image_source", string(SourceUpstreamRegistry),
		"upstream", h.upstream.String(),
		"manifest_digest", result.ManifestDigest,
		"peer_failure_reason", pull.Reason)
	return result
}

func (h *pullThroughHandler) log(message string, args ...any) {
	if h.logger == nil {
		return
	}
	h.logger.Info(message, args...)
}

// manifestReferenceFromPath extracts "repository:tag" from an OCI manifest path
// such as /v2/wayfinder/fixture/manifests/v1. It returns false for anything
// that is not a manifest read, so blob traffic is never intercepted.
func manifestReferenceFromPath(path string) (string, bool) {
	const prefix = "/v2/"
	if !strings.HasPrefix(path, prefix) {
		return "", false
	}
	rest := path[len(prefix):]

	const marker = "/manifests/"
	index := strings.LastIndex(rest, marker)
	if index <= 0 || index+len(marker) >= len(rest) {
		return "", false
	}
	repository := rest[:index]
	reference := rest[index+len(marker):]
	if repository == "" || reference == "" || strings.Contains(reference, "/") {
		return "", false
	}
	// Reject a reference the OCI parser would not accept, so a hostile path can
	// never reach the importer. A digest reference is rejected here on purpose:
	// it is addressed by content rather than by a tag, and is served only from
	// whatever is already stored.
	if _, err := oci.ParseReference(repository + ":" + reference); err != nil {
		return "", false
	}
	return repository + ":" + reference, true
}

// mustDigestOf extracts the digest from a "name@sha256:..." reference. It is only
// called after manifestReferenceFromPath has accepted the reference, so a failure
// is not reachable; an unparsable digest yields the zero value, which Has rejects.
func mustDigestOf(reference string) oci.Digest {
	at := strings.Index(reference, "@")
	if at < 0 {
		return ""
	}
	digest, err := oci.ParseDigest(reference[at+1:])
	if err != nil {
		return ""
	}
	return digest
}

// captureWriter records a response so it can be replayed or discarded.
type captureWriter struct {
	header http.Header
	body   bytes.Buffer
	status int
}

func (c *captureWriter) Header() http.Header { return c.header }

func (c *captureWriter) WriteHeader(status int) {
	if c.status == 0 {
		c.status = status
	}
}

func (c *captureWriter) Write(payload []byte) (int, error) {
	if c.status == 0 {
		c.status = http.StatusOK
	}
	return c.body.Write(payload)
}

func copyHeader(destination, source http.Header) {
	for key, values := range source {
		for _, value := range values {
			destination.Add(key, value)
		}
	}
}

// portOf is a small helper for building endpoints in logs and errors.
func portOf(port int) string { return strconv.Itoa(port) }
