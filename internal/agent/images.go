package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"wayfinder/internal/oci"
	"wayfinder/internal/oci/content"
	"wayfinder/internal/oci/images"
	"wayfinder/internal/oci/importer"
	"wayfinder/internal/oci/registry"
)

// ImagesResponse is the body of GET /images. It advertises the images this node
// can actually serve, derived from verified local content rather than from a
// tag list or from kubelet inventory, so a peer that trusts this advertisement
// cannot be sent to a node that would fail the pull.
type ImagesResponse struct {
	Node       string          `json:"node"`
	ImageCount int             `json:"image_count"`
	Images     []images.Record `json:"images"`
	// Complete is false when the node has no content store configured, which is
	// the case for an agent that only reports kubelet inventory.
	Complete    bool      `json:"complete"`
	Notice      string    `json:"notice,omitempty"`
	GeneratedAt time.Time `json:"generated_at"`
}

// ImportImageRequest is the body of POST /images. It asks this agent to pull an
// image from an upstream registry into its own content store, after which the
// image is advertised by GET /images.
type ImportImageRequest struct {
	// Reference is the image to import, for example "wayfinder/fixture:v1". The
	// registry is normally supplied by Source so the reference stays in the
	// familiar repository form, but a fully qualified reference is accepted too.
	Reference string `json:"reference"`
	// Source optionally overrides the configured upstream registry.
	Source string `json:"source,omitempty"`
	// Scheme optionally overrides the configured scheme for this request.
	Scheme string `json:"scheme,omitempty"`
	// Registry optionally overrides only the host part of the source.
	Registry string `json:"registry,omitempty"`
}

// ImportImageResponse reports a completed import.
type ImportImageResponse struct {
	Node         string   `json:"node"`
	Reference    string   `json:"reference"`
	Digest       string   `json:"digest"`
	MediaType    string   `json:"media_type"`
	ConfigDigest string   `json:"config_digest"`
	LayerDigests []string `json:"layer_digests,omitempty"`
	BytesFetched int64    `json:"bytes_fetched"`
	BlobsFetched int      `json:"blobs_fetched"`
	BlobsReused  int      `json:"blobs_reused"`
	// NowAvailable is the availability answer for the reference after the
	// import, so a caller does not have to issue a second request to learn
	// whether the image really landed.
	NowAvailable bool `json:"now_available"`
}

// handleImages serves GET (advertise) and POST (import).
//
// The read path is what other agents consume, and it is intentionally cheap: it
// walks each manifest and stats the blobs it references, which is a handful of
// stat calls per image rather than a full re-hash. The importer verifies every
// byte on the way in, and List excludes anything whose content is not fully
// present, so a cheap presence check is what "available" has to mean here.
func (s *Server) handleImages(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		s.serveImages(w, r)
	case http.MethodPost:
		s.serveImportImage(w, r)
	default:
		w.Header().Set("Allow", "GET, HEAD, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) serveImages(w http.ResponseWriter, r *http.Request) {
	response := ImagesResponse{
		Node:        s.nodeName,
		Images:      []images.Record{},
		Complete:    true,
		GeneratedAt: time.Now().UTC(),
	}
	if s.imageCatalog == nil {
		response.Complete = false
		response.Notice = "no Wayfinder content store is configured on this agent; " +
			"images are not advertised from verified local content"
		writeJSON(w, http.StatusOK, response)
		return
	}

	records, err := s.imageCatalog.ListComplete()
	if err != nil {
		slog.Error("failed to list local images", "node", s.nodeName, "error", err)
		http.Error(w, fmt.Sprintf("failed to list local images: %v", err), http.StatusInternalServerError)
		return
	}
	response.Images = records
	response.ImageCount = len(records)
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) serveImportImage(w http.ResponseWriter, r *http.Request) {
	if s.imageImporter == nil || s.imageCatalog == nil {
		http.Error(w, "this agent has no Wayfinder content store configured", http.StatusServiceUnavailable)
		return
	}

	var req ImportImageRequest
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	decoder := json.NewDecoder(io.LimitReader(r.Body, 64<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&req); err != nil {
		http.Error(w, fmt.Sprintf("invalid JSON request body: %v", err), http.StatusBadRequest)
		return
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			err = errors.New("multiple JSON values")
		}
		http.Error(w, fmt.Sprintf("invalid JSON request body: %v", err), http.StatusBadRequest)
		return
	}

	req.Reference = strings.TrimSpace(req.Reference)
	if req.Reference == "" {
		http.Error(w, "missing required field: 'reference'", http.StatusBadRequest)
		return
	}
	if len(req.Reference) > 512 {
		http.Error(w, "reference must be 512 characters or fewer", http.StatusBadRequest)
		return
	}

	reference, err := oci.ParseReference(req.Reference)
	if err != nil {
		http.Error(w, fmt.Sprintf("invalid reference: %v", err), http.StatusBadRequest)
		return
	}

	source, err := s.resolveImageSource(reference, req)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()

	result, err := s.imageImporter.Import(ctx, source, reference)
	if err != nil {
		status := http.StatusBadGateway
		switch {
		case errors.Is(err, importer.ErrInvalidSource):
			status = http.StatusBadRequest
		case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
			status = http.StatusGatewayTimeout
		}
		slog.Warn("image import failed", "node", s.nodeName,
			"reference", reference.String(),
			"source", source.String(),
			"error", err,
		)
		http.Error(w, fmt.Sprintf("import %s: %v", reference, err), status)
		return
	}

	layerDigests := make([]string, 0, len(result.Layers))
	for _, layer := range result.Layers {
		layerDigests = append(layerDigests, layer.Digest.String())
	}
	slog.Info("image imported",
		"node", s.nodeName,
		"reference", reference.String(),
		"digest", result.Manifest.Digest,
		"bytes_fetched", result.BytesFetched,
		"blobs_fetched", result.BlobsFetched,
		"blobs_reused", result.BlobsReused,
	)

	writeJSON(w, http.StatusOK, ImportImageResponse{
		Node:         s.nodeName,
		Reference:    reference.String(),
		Digest:       result.Manifest.Digest.String(),
		MediaType:    result.Manifest.MediaType,
		ConfigDigest: result.Config.Digest.String(),
		LayerDigests: layerDigests,
		BytesFetched: result.BytesFetched,
		BlobsFetched: result.BlobsFetched,
		BlobsReused:  result.BlobsReused,
		// Availability is read back from the catalog rather than assumed, so the
		// response states what is actually true. The full reference is used, not
		// Reference.Name(), because Name() drops the tag and would then be
		// resolved as ":latest" and report a false negative.
		NowAvailable: s.imageCatalog.Has(reference.String()),
	})
}

// resolveImageSource decides which registry to import from. A request may
// override the host, the whole source, or nothing at all; a reference that
// carries its own registry and no override uses that registry.
func (s *Server) resolveImageSource(reference oci.Reference, req ImportImageRequest) (importer.Source, error) {
	source := s.imageSource

	if raw := strings.TrimSpace(req.Source); raw != "" {
		parsed, err := parseSource(raw)
		if err != nil {
			return importer.Source{}, err
		}
		source = parsed
	}
	if host := strings.TrimSpace(req.Registry); host != "" {
		scheme := source.Scheme
		if scheme == "" {
			scheme = "https"
		}
		source = importer.Source{Scheme: scheme, Host: host}
	}
	if scheme := strings.TrimSpace(req.Scheme); scheme != "" {
		if scheme != "http" && scheme != "https" {
			return importer.Source{}, fmt.Errorf("%w: scheme %q must be http or https", importer.ErrInvalidSource, scheme)
		}
		source.Scheme = scheme
	}
	// A fully qualified reference with no explicit override is self-describing.
	if source.Host == "" && reference.Registry != "" {
		source = importer.Source{Scheme: source.Scheme, Host: reference.Registry}
	}
	if err := source.Validate(); err != nil {
		return importer.Source{}, fmt.Errorf("no usable registry for %s: %w", reference, err)
	}
	return source, nil
}

// parseSource accepts either "host:port" or a full "scheme://host:port" URL.
func parseSource(raw string) (importer.Source, error) {
	if strings.Contains(raw, "://") {
		parsed, err := url.Parse(raw)
		if err != nil {
			return importer.Source{}, fmt.Errorf("%w: %v", importer.ErrInvalidSource, err)
		}
		return importer.Source{Scheme: parsed.Scheme, Host: parsed.Host}, nil
	}
	return importer.Source{Scheme: "http", Host: raw}, nil
}

// SetImageService attaches the node's Wayfinder content store, so the agent can
// advertise verified local images and import new ones. Passing nil for both
// disables the feature, which is the state of an agent that has no content
// store mounted.
func (s *Server) SetImageService(catalog *images.Catalog, imp *importer.Importer, source importer.Source) {
	s.imageMu.Lock()
	defer s.imageMu.Unlock()
	s.imageCatalog = catalog
	s.imageImporter = imp
	s.imageSource = source
	s.imagePuller = nil
	s.ociHandler = nil

	if imp == nil {
		return
	}
	// Serve this node's content through the existing OCI distribution handler, so
	// a peer can fetch from this agent using exactly the protocol the
	// wayfinder-registry binary serves. This is the same handler, not a second
	// implementation, and the store comes from the importer so there is provably
	// one content store per node.
	ociHandler, err := registry.NewHandler(imp.Store(), nil)
	if err != nil {
		// imp.Store() is non-nil here, so this cannot fire; log rather than panic.
		slog.Error("could not mount the OCI handler on the agent", "error", err)
		return
	}

	// The puller is what turns a containerd miss into a peer-sourced fetch. It is
	// built here rather than injected so that the peer table, the scoring engine
	// and the locality source are all the ones this server already owns, and so
	// the OCI endpoint is never mounted without a way to satisfy it.
	puller, err := NewImagePuller(s.peerTable, s.scoringEngine, imp,
		s.currentLocalLocality, defaultPullThroughTimeout, nil)
	if err != nil {
		slog.Error("could not build the image puller", "error", err)
		return
	}
	s.imagePuller = puller

	// The mounted endpoint is the existing read-only OCI handler wrapped in
	// pull-through behaviour, so a normal containerd pull reaches Wayfinder peer
	// selection without anything calling /pull-image first.
	pullThrough, err := newPullThroughHandler(ociHandler, imp.Store(), puller, imp, source,
		defaultPullThroughTimeout, slog.Default())
	if err != nil {
		slog.Error("could not build the pull-through handler", "error", err)
		return
	}
	s.ociHandler = pullThrough
}

// defaultPullThroughTimeout bounds how long a single containerd-triggered fetch
// may take, including peer fallback and the upstream registry attempt.
const defaultPullThroughTimeout = 3 * time.Minute

// mountOCIHandler registers the OCI distribution routes on an agent.
//
// It dispatches through the server rather than capturing the handler value, so a
// content store attached after the mux was built is still honoured, and so the
// routes exist even on an agent that has no store yet (which then answers 503).
func (s *Server) mountOCIHandler(mux *http.ServeMux) {
	dispatch := func(w http.ResponseWriter, r *http.Request) {
		s.imageMu.RLock()
		ociHandler := s.ociHandler
		s.imageMu.RUnlock()
		if ociHandler == nil {
			http.Error(w, "this agent has no Wayfinder content store configured", http.StatusServiceUnavailable)
			return
		}
		ociHandler.ServeHTTP(w, r)
	}
	mux.HandleFunc("/v2/", dispatch)
	mux.HandleFunc("/v2", dispatch)
}

// ImageCatalog returns the node's catalog, or nil when images are disabled.
func (s *Server) ImageCatalog() *images.Catalog {
	s.imageMu.Lock()
	defer s.imageMu.Unlock()
	return s.imageCatalog
}

// buildContentStore opens a content store and derives the catalog and importer
// used by the agent. It is exported through the agent wiring rather than
// duplicated, so the registry binary and the agent share exactly one way of
// building these three objects.
func buildContentStore(root string, source importer.Source) (*images.Catalog, *importer.Importer, error) {
	store, err := content.NewStore(root)
	if err != nil {
		return nil, nil, fmt.Errorf("open content store at %s: %w", root, err)
	}
	catalog, err := images.NewCatalog(store)
	if err != nil {
		return nil, nil, err
	}
	imp, err := importer.New(store, importer.Options{})
	if err != nil {
		return nil, nil, err
	}
	return catalog, imp, nil
}
