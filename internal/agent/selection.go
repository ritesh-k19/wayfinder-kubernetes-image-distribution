package agent

import (
	"sort"
	"strconv"
	"strings"
	"time"

	"wayfinder/internal/models"
	"wayfinder/internal/scoring"
)

// ImageSelectionSource identifies which evidence of image availability a
// selection decision is allowed to rely on.
type ImageSelectionSource string

const (
	// SourceContent selects only from peers that hold the image as verified
	// Wayfinder content, discovered through their /images advertisement in
	// Checkpoint 2B. This is the trustworthy source: the content was imported
	// and every blob was checked against its declared SHA-256 digest.
	SourceContent ImageSelectionSource = "content"

	// SourceKubelet selects using the kubelet's own Node.Status.Images
	// inventory. It is kept because it is the pre-existing behaviour and
	// because the inventory is still useful telemetry, but it is explicitly not
	// proof that this project holds verifiable content: a kubelet reports names
	// it has unpacked, not digests Wayfinder can vouch for.
	SourceKubelet ImageSelectionSource = "kubelet"
)

// ImagePeerSelection is the outcome of ranking peers for one image request.
//
// It embeds models.SelectionResult, which is the existing scoring engine's own
// result type, so the full score evidence (every normalized and weighted
// component, per candidate) is preserved verbatim rather than re-summarised.
// The extra fields add what Checkpoint 2D needs in order to actually fetch from
// the winner: the peer's endpoint and the manifest digest it advertised.
type ImagePeerSelection struct {
	models.SelectionResult

	// ImageReference is the reference that was requested.
	ImageReference string `json:"image_requested_reference"`
	// Source records which availability evidence was used.
	Source ImageSelectionSource `json:"source"`

	// SelectedPeerEndpoint is the advertised address of the winner, empty when
	// there was no winner.
	SelectedPeerIP   string `json:"selected_peer_ip,omitempty"`
	SelectedPeerPort int    `json:"selected_peer_port,omitempty"`
	// SelectedImageDigest is the manifest digest the winner advertised for the
	// requested image. Checkpoint 2D should fetch this exact digest rather than
	// trusting the tag, since tags can move.
	SelectedImageDigest string `json:"selected_image_digest,omitempty"`

	// CandidateDigests maps every candidate peer to the digest it advertised, so
	// the decision can be audited or a fetch pinned without re-querying peers.
	CandidateDigests map[string]string `json:"candidate_digests,omitempty"`

	// ImageHolderCount is how many peers advertised the image at all, including
	// any that were then excluded by the engine's health gate. It separates
	// "nobody has the image" from "the image exists but no holder was eligible".
	ImageHolderCount int `json:"image_holder_count"`
}

// Selected reports whether a peer was chosen.
func (s ImagePeerSelection) Selected() bool {
	return s.SelectedPeerID != "" && !s.IsRegistryFallback
}

// SelectPeerForImage ranks the peers that can serve an image using the existing
// scoring engine.
//
// The engine is the single source of truth for ranking: this function only
// decides which peers are presented to it and with what data. It deliberately
// does not compute, adjust or re-order any score.
//
// With SourceContent the candidate set is exactly the peers whose last
// successful /images poll advertised the requested image. A peer that did not
// advertise it is never handed to the engine at all, so it cannot be selected
// however good its telemetry looks. That is the property that distinguishes this
// from "pick the best node in the cluster".
func (pt *PeerTable) SelectPeerForImage(
	engine *scoring.Engine,
	reference string,
	clientLocality models.Locality,
	source ImageSelectionSource,
) ImagePeerSelection {
	reference = strings.TrimSpace(reference)

	selection := ImagePeerSelection{
		ImageReference:   reference,
		Source:           source,
		CandidateDigests: map[string]string{},
	}

	if engine == nil {
		selection.IsRegistryFallback = true
		selection.FallbackReason = "no scoring engine is configured"
		selection.Reason = "Fallback to central registry: " + selection.FallbackReason
		return selection
	}
	if reference == "" {
		selection.IsRegistryFallback = true
		selection.FallbackReason = "no image reference was supplied"
		selection.Reason = "Fallback to central registry: " + selection.FallbackReason
		return selection
	}

	var (
		snapshots []models.PeerSnapshot
		claims    map[string]PeerImageClaim
	)

	if source == SourceKubelet {
		// Pre-existing behaviour: the whole peer table, gated by the kubelet
		// inventory through the engine's own image check.
		snapshots = pt.ToPeerSnapshots(false, reference)
		claims = map[string]PeerImageClaim{}
	} else {
		snapshots, claims = pt.scoringCandidatesForContent(reference)
		selection.ImageHolderCount = len(claims)
		for peerID, claim := range claims {
			selection.CandidateDigests[peerID] = claim.Digest
		}
	}

	// The engine decides eligibility, scoring and ordering. Everything below is
	// a faithful copy of its verdict.
	decision := engine.SelectBestPeer(snapshots, reference, clientLocality)
	selection.SelectionResult = decision

	// Attach the winner's endpoint and digest from the verified advertisement.
	if claim, ok := claims[decision.SelectedPeerID]; ok && decision.SelectedPeerID != "" {
		selection.SelectedPeerIP = claim.PodIP
		selection.SelectedPeerPort = claim.Port
		selection.SelectedImageDigest = claim.Digest
	}

	// When nothing was eligible, say which of the two very different reasons
	// applied, because "the image does not exist" and "every holder is
	// unhealthy" call for different follow-up.
	if decision.IsRegistryFallback {
		switch {
		case source == SourceContent && selection.ImageHolderCount == 0:
			selection.FallbackReason = "no peer advertises " + reference +
				" as verified Wayfinder content"
			selection.Reason = selection.FallbackReason
		case source == SourceContent:
			selection.FallbackReason = "all " + strconv.Itoa(selection.ImageHolderCount) +
				" peers advertising " + reference + " were rejected as ineligible"
			selection.Reason = selection.FallbackReason
		}
	}
	return selection
}

// scoringCandidatesForContent builds scoring input from exactly the peers that
// advertised the requested image, using their real telemetry.
//
// The returned snapshots carry the verified image in AvailableImages so that the
// engine's own image gate passes for the right reason: the data says the peer
// really holds the content. The gate is not bypassed, disabled or taught a new
// rule; it is simply given a truthful answer, and it will still reject any peer
// whose content turns out to be missing.
func (pt *PeerTable) scoringCandidatesForContent(reference string) ([]models.PeerSnapshot, map[string]PeerImageClaim) {
	claims := pt.PeersWithContentImage(reference)
	if len(claims) == 0 {
		return nil, nil
	}

	// A digest-pinned request must resolve every claim back to one manifest
	// digest, so each candidate's snapshot is built from its own verified claim.
	pt.mu.RLock()
	defer pt.mu.RUnlock()

	snapshots := make([]models.PeerSnapshot, 0, len(claims))
	byID := make(map[string]PeerImageClaim, len(claims))
	for _, claim := range claims {
		peer, exists := pt.peers[claim.NodeName]
		if !exists {
			// The peer disappeared between the claim lookup and here.
			continue
		}
		image := peer.ContentImages[reference]
		if image.Digest == "" {
			// Refuse to present a candidate we cannot pin by digest.
			continue
		}
		byID[claim.NodeName] = claim

		// The verified content becomes the peer's image set for this request.
		// It is keyed by the requested reference so the engine's HasImage check
		// matches it directly.
		images := map[string]models.ContainerImage{
			reference: {Name: repositoryOf(reference), Tag: tagOf(reference), Digest: image.Digest},
		}

		snapshots = append(snapshots, buildSnapshot(peer, images, pt.effectiveHealthLocked(peer)))
	}

	sort.Slice(snapshots, func(i, j int) bool { return snapshots[i].ID < snapshots[j].ID })
	return snapshots, byID
}

// buildSnapshot converts one peer entry into the immutable snapshot the scoring
// engine consumes. It is the single conversion used by both selection sources,
// so telemetry cannot be mapped one way for kubelet selection and another way
// for content selection.
func buildSnapshot(peer *PeerEntry, images map[string]models.ContainerImage, health models.HealthStatus) models.PeerSnapshot {
	return models.PeerSnapshot{
		ID:       peer.NodeName,
		Locality: peer.Locality,
		Health:   health,
		Telemetry: models.NewTelemetry(
			peer.InterAgentHTTPRTTMs,
			1000.0, // baseline bandwidth is not measured in this prototype
			peer.CPUPercent,
			peer.MemoryPercent,
			0.0, // packet-loss probing is intentionally deferred
			peer.ActiveTransfers,
		),
		AvailableImages: images,
	}
}

// effectiveHealthLocked applies the same staleness and readiness rules the rest
// of the agent uses: a peer that has not answered recently, or whose pod is not
// ready, is unhealthy for scoring purposes even if its last report said
// otherwise. The caller must hold at least a read lock.
func (pt *PeerTable) effectiveHealthLocked(peer *PeerEntry) models.HealthStatus {
	health := peer.Health
	if peer.LastScraped.IsZero() ||
		time.Since(peer.LastScraped) > pt.maxTelemetryAgeLocked() ||
		(peer.PodReadyKnown && !peer.Ready) {
		health = models.HealthUnhealthy
	}
	return health
}

func (pt *PeerTable) maxTelemetryAgeLocked() time.Duration {
	if pt.maxTelemetryAge <= 0 {
		return defaultPeerTelemetryMaxAge
	}
	return pt.maxTelemetryAge
}

// repositoryOf returns the repository part of a "repository:tag" reference.
// It is a best-effort display helper only; resolution goes through
// PeersWithContentImage, which uses the real key the peer advertised.
func repositoryOf(reference string) string {
	if colon := strings.LastIndex(reference, ":"); colon > strings.LastIndex(reference, "/") {
		return reference[:colon]
	}
	return reference
}

// tagOf returns the tag part of a "repository:tag" reference, if any.
func tagOf(reference string) string {
	if colon := strings.LastIndex(reference, ":"); colon > strings.LastIndex(reference, "/") {
		return reference[colon+1:]
	}
	return ""
}
