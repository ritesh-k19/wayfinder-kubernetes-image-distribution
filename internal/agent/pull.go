package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"wayfinder/internal/models"
	"wayfinder/internal/oci"
	"wayfinder/internal/oci/importer"
	"wayfinder/internal/scoring"
)

// PullAttempt records one attempt to fetch an image from one peer.
//
// Every failure mode is captured rather than collapsed, because "the peer failed"
// and "the peer served bytes that did not match its descriptor" are different
// events and a reader of the log needs to tell them apart.
type PullAttempt struct {
	PeerID   string `json:"peer"`
	Endpoint string `json:"endpoint"`
	// Digest is the manifest digest this attempt was pinned to. It comes from the
	// peer's advertisement and is never re-derived from the tag.
	Digest string `json:"digest"`
	// Score is the existing scoring engine's score for this peer, so the record
	// shows why this peer was tried at this point in the order.
	Score float64 `json:"score"`

	Succeeded bool   `json:"succeeded"`
	Error     string `json:"error,omitempty"`
	// ErrorKind classifies the failure so a caller can react without string
	// matching. It is one of "connection", "verification", "missing",
	// "malformed", "unsupported", "too_large", "timeout" or "unknown".
	ErrorKind string `json:"error_kind,omitempty"`

	BytesFetched int64 `json:"bytes_fetched"`
	BlobsFetched int   `json:"blobs_fetched"`
	BlobsReused  int   `json:"blobs_reused"`
	DurationMS   int64 `json:"duration_ms"`
}

// PullResult is the outcome of a whole pull, across every peer that was tried.
type PullResult struct {
	Image     string `json:"image"`
	Succeeded bool   `json:"succeeded"`
	// Source is "peer:<node>" on success, or "registry" when no peer could supply
	// the image. It is never set optimistically.
	Source string `json:"source"`
	// RegistryFallback is true when peer distribution failed and the caller
	// should fall back to the central registry.
	RegistryFallback bool   `json:"registry_fallback"`
	Reason           string `json:"reason"`

	ManifestDigest string   `json:"manifest_digest,omitempty"`
	ConfigDigest   string   `json:"config_digest,omitempty"`
	LayerDigests   []string `json:"layer_digests,omitempty"`
	TotalBytes     int64    `json:"total_bytes"`

	// CandidateCount is how many peers were eligible before any attempt, and
	// Attempts records what actually happened, in the order it happened.
	CandidateCount int           `json:"candidate_count"`
	Attempts       []PullAttempt `json:"attempts"`
}

// ImagePuller fetches an image from the peers that Checkpoint 2C selected.
//
// It composes existing components rather than reimplementing them. Peer ranking
// and eligibility come from the existing scoring engine via SelectPeerForImage.
// The fetch itself is internal/oci/importer, which already verifies the manifest
// and every blob against its declared SHA-256 digest, streams blobs, skips blobs
// it already holds, and writes only through content.Store.PutVerified. There is
// deliberately no second OCI client here.
type ImagePuller struct {
	peerTable *PeerTable
	engine    *scoring.Engine
	importer  *importer.Importer
	locality  func() models.Locality
	timeout   time.Duration
	logger    *slog.Logger
}

// NewImagePuller constructs a puller. A nil logger disables attempt logging.
func NewImagePuller(
	peerTable *PeerTable,
	engine *scoring.Engine,
	imp *importer.Importer,
	locality func() models.Locality,
	timeout time.Duration,
	logger *slog.Logger,
) (*ImagePuller, error) {
	if peerTable == nil {
		return nil, errors.New("image puller requires a peer table")
	}
	if engine == nil {
		return nil, errors.New("image puller requires a scoring engine")
	}
	if imp == nil {
		return nil, errors.New("image puller requires an importer")
	}
	if locality == nil {
		locality = func() models.Locality { return models.Locality{} }
	}
	if timeout <= 0 {
		timeout = 2 * time.Minute
	}
	return &ImagePuller{
		peerTable: peerTable,
		engine:    engine,
		importer:  imp,
		locality:  locality,
		timeout:   timeout,
		logger:    logger,
	}, nil
}

// pullCandidate pairs a peer's engine score with the endpoint and digest it
// advertised.
type pullCandidate struct {
	PeerID   string
	Endpoint string
	Digest   string
	Score    float64
}

// PullImage fetches an image from the peers that hold it, in score order,
// falling back to the next peer whenever one fails.
//
// The order comes from the existing scoring engine. Nothing here ranks, filters
// or reorders peers: a candidate is attempted because the engine marked it
// eligible, and the order is the engine's own ascending score.
func (p *ImagePuller) PullImage(ctx context.Context, imageRef string) PullResult {
	imageRef = strings.TrimSpace(imageRef)
	result := PullResult{Image: imageRef, Attempts: []PullAttempt{}}

	reference, err := oci.ParseReference(imageRef)
	if err != nil {
		result.Reason = fmt.Sprintf("invalid image reference %q: %v", imageRef, err)
		result.RegistryFallback = true
		result.Source = "registry"
		return result
	}

	// Ranking and eligibility: the existing engine, fed with verified content
	// availability from Checkpoint 2B/2C.
	selection := p.peerTable.SelectPeerForImage(p.engine, imageRef, p.locality(), SourceContent)
	candidates := p.orderedCandidates(selection)

	result.CandidateCount = len(candidates)
	if len(candidates) == 0 {
		result.RegistryFallback = true
		result.Source = "registry"
		// Reuse the selection's own explanation so the two stages cannot
		// disagree about why there is nothing to fetch from.
		result.Reason = selection.Reason
		if result.Reason == "" {
			result.Reason = "no peer advertises " + imageRef + " as verified Wayfinder content"
		}
		p.log("peer distribution unavailable", "image", imageRef,
			"image_holder_count", selection.ImageHolderCount,
			"reason", result.Reason)
		return result
	}

	for _, candidate := range candidates {
		attempt := p.attemptCandidate(ctx, reference, candidate)
		result.Attempts = append(result.Attempts, attempt)
		result.TotalBytes += attempt.BytesFetched

		if !attempt.Succeeded {
			p.log("peer fetch failed, falling back",
				"image", imageRef,
				"peer", attempt.PeerID,
				"endpoint", attempt.Endpoint,
				"digest", attempt.Digest,
				"error_kind", attempt.ErrorKind,
				"error", attempt.Error)
			continue
		}

		// Success. The importer has already verified and stored every blob.
		result.Succeeded = true
		result.Source = "peer:" + attempt.PeerID
		result.ManifestDigest = attempt.Digest
		p.log("image fetched from peer",
			"image", imageRef,
			"peer", attempt.PeerID,
			"endpoint", attempt.Endpoint,
			"digest", attempt.Digest,
			"score", candidate.Score,
			"bytes_fetched", attempt.BytesFetched,
			"blobs_fetched", attempt.BlobsFetched,
			"blobs_reused", attempt.BlobsReused,
			"duration_ms", attempt.DurationMS,
			"attempts", len(result.Attempts))
		break
	}

	if result.Succeeded {
		// Read the stored manifest back to report the full verified set, so the
		// caller sees exactly what is now servable.
		p.describeStored(&result, reference)
		return result
	}

	result.RegistryFallback = true
	result.Source = "registry"
	result.Reason = fmt.Sprintf("peer distribution failed for %s: all %d eligible peer(s) failed", imageRef, len(result.Attempts))
	p.log("peer distribution failed",
		"image", imageRef,
		"attempts", len(result.Attempts),
		"candidates", len(candidates))
	return result
}

// attemptCandidate performs one import attempt against one peer, pinned to the
// digest that peer advertised.
func (p *ImagePuller) attemptCandidate(ctx context.Context, reference oci.Reference, candidate pullCandidate) PullAttempt {
	attempt := PullAttempt{
		PeerID:   candidate.PeerID,
		Endpoint: candidate.Endpoint,
		Digest:   candidate.Digest,
		Score:    candidate.Score,
	}

	if candidate.Endpoint == "" {
		attempt.Error = "peer advertised the image but no endpoint is known"
		attempt.ErrorKind = "missing"
		return attempt
	}

	// The fetch is pinned to the manifest digest the peer advertised, not to the
	// tag. A peer therefore cannot satisfy the request with a different manifest
	// that happens to sit behind the same tag.
	pinned, err := oci.ParseDigest(candidate.Digest)
	if err != nil {
		attempt.Error = fmt.Sprintf("peer advertised an unusable digest %q: %v", candidate.Digest, err)
		attempt.ErrorKind = "malformed"
		return attempt
	}

	source := importer.Source{Scheme: "http", Host: candidate.Endpoint}

	attemptCtx, cancel := context.WithTimeout(ctx, p.timeout)
	defer cancel()

	started := time.Now()
	imported, err := p.importer.Import(attemptCtx, source, reference.WithDigest(pinned))
	attempt.DurationMS = time.Since(started).Milliseconds()

	if err != nil {
		attempt.Error = err.Error()
		attempt.ErrorKind = classifyPullError(err)
		return attempt
	}

	attempt.Succeeded = true
	attempt.BytesFetched = imported.BytesFetched
	attempt.BlobsFetched = imported.BlobsFetched
	attempt.BlobsReused = imported.BlobsReused
	attempt.Digest = imported.Manifest.Digest.String()
	return attempt
}

// describeStored reads the freshly stored manifest back out of the content store
// and records the verified digest set, so the result describes what is actually
// servable rather than what was requested.
func (p *ImagePuller) describeStored(result *PullResult, reference oci.Reference) {
	store := p.importer.Store()
	descriptor, err := store.ResolveDescriptor(reference.Repository, reference.ReferenceValue())
	if err != nil {
		p.log("could not resolve the stored manifest", "image", result.Image, "error", err)
		return
	}
	manifestBytes, err := store.ReadAll(descriptor.Digest, true)
	if err != nil {
		p.log("stored manifest failed verification", "image", result.Image, "error", err)
		return
	}
	manifest, err := oci.ParseAndVerifyManifest(manifestBytes, descriptor.Digest)
	if err != nil {
		p.log("stored content is not a valid manifest", "image", result.Image, "error", err)
		return
	}
	result.ManifestDigest = descriptor.Digest.String()
	result.ConfigDigest = manifest.ConfigDescriptor().Digest.String()
	for _, layer := range manifest.LayerDescriptors() {
		result.LayerDigests = append(result.LayerDigests, layer.Digest.String())
	}
}

// orderedCandidates turns a selection into the attempt order: eligible peers
// only, ascending by the engine's score.
func (p *ImagePuller) orderedCandidates(selection ImagePeerSelection) []pullCandidate {
	// The endpoint and digest come from the peer's verified advertisement.
	endpoints := make(map[string]PeerImageClaim)
	for _, claim := range p.peerTable.PeersWithContentImage(selection.ImageReference) {
		endpoints[claim.NodeName] = claim
	}

	candidates := make([]pullCandidate, 0, len(selection.CandidateScores))
	for _, breakdown := range selection.CandidateScores {
		// The engine's eligibility decision is authoritative and is not second
		// guessed here.
		if !breakdown.Eligible {
			continue
		}
		claim, ok := endpoints[breakdown.PeerID]
		if !ok {
			continue
		}
		// A peer that never pinned a digest cannot be fetched safely.
		digest := selection.CandidateDigests[breakdown.PeerID]
		if digest == "" {
			digest = claim.Digest
		}
		if digest == "" {
			continue
		}
		endpoint := ""
		if claim.PodIP != "" {
			endpoint = claim.PodIP + ":" + strconv.Itoa(claim.Port)
		}
		candidates = append(candidates, pullCandidate{
			PeerID:   breakdown.PeerID,
			Endpoint: endpoint,
			Digest:   digest,
			Score:    breakdown.TotalScore,
		})
	}

	// Ascending score: the engine's own verdict decides who is tried first.
	sort.SliceStable(candidates, func(i, j int) bool { return candidates[i].Score < candidates[j].Score })
	return candidates
}

// classifyPullError maps an import failure onto a stable kind.
//
// The distinction that matters most is verification: a peer that served bytes
// which did not match its descriptor is treated exactly like a peer that could
// not be reached, because from the caller's point of view both are unusable.
func classifyPullError(err error) string {
	switch {
	case errors.Is(err, importer.ErrDigestMismatch), errors.Is(err, importer.ErrSizeMismatch):
		return "verification"
	case errors.Is(err, importer.ErrNotFound):
		return "missing"
	case errors.Is(err, importer.ErrMalformedManifest):
		return "malformed"
	case errors.Is(err, importer.ErrUnsupportedMediaType):
		return "unsupported"
	case errors.Is(err, importer.ErrTooLarge):
		return "too_large"
	case errors.Is(err, importer.ErrInvalidSource):
		return "missing"
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return "timeout"
	case err != nil && isConnectionError(err):
		return "connection"
	default:
		return "unknown"
	}
}

// isConnectionError reports whether an import failure was a transport problem
// rather than a content problem. The importer wraps the http.Client error, so the
// message is the signal available without a typed transport error.
func isConnectionError(err error) bool {
	message := err.Error()
	for _, needle := range []string{
		"connection refused",
		"no such host",
		"i/o timeout",
		"network is unreachable",
		"EOF",
		"connection reset",
		"server closed",
		"dial tcp",
	} {
		if strings.Contains(message, needle) {
			return true
		}
	}
	return false
}

func (p *ImagePuller) log(message string, args ...any) {
	if p.logger == nil {
		return
	}
	p.logger.Info(message, args...)
}

// PullImageRequest is the body of POST /pull-image.
type PullImageRequest struct {
	Image string `json:"image"`
	// TimeoutSeconds optionally shortens the per-peer timeout, which is useful
	// when deliberately exercising fallback.
	TimeoutSeconds int `json:"timeout_seconds,omitempty"`
}

// handlePullImage serves POST /pull-image. It is the test and demo hook for the
// whole path: select peers, fetch by digest with verification, and fall back.
func (s *Server) handlePullImage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req PullImageRequest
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

	req.Image = strings.TrimSpace(req.Image)
	if req.Image == "" {
		http.Error(w, "missing required field: 'image'", http.StatusBadRequest)
		return
	}

	puller := s.imagePuller
	if puller == nil {
		http.Error(w, "this agent has no Wayfinder content store configured, so it cannot fetch images",
			http.StatusServiceUnavailable)
		return
	}
	if req.TimeoutSeconds > 0 {
		// A per-request override, without mutating shared state.
		puller = puller.withTimeout(time.Duration(req.TimeoutSeconds) * time.Second)
	}

	result := puller.PullImage(r.Context(), req.Image)
	writeJSON(w, http.StatusOK, result)
}

// withTimeout returns a copy of the puller with a different per-peer timeout, so
// one request cannot change the timeout every other request uses.
func (p *ImagePuller) withTimeout(timeout time.Duration) *ImagePuller {
	clone := *p
	clone.timeout = timeout
	return &clone
}

// SetImagePuller attaches the puller used by POST /pull-image.
func (s *Server) SetImagePuller(puller *ImagePuller) {
	s.imageMu.Lock()
	defer s.imageMu.Unlock()
	s.imagePuller = puller
}
