// Package images answers "does this node have image X, and at what digest?"
// from a Wayfinder content store.
//
// Availability is deliberately stricter than "a tag exists". The content store
// keeps a tag index, and a tag can outlive the blobs behind it, so this package
// always walks the manifest and confirms that the config and every layer are
// actually present before reporting an image as available. That matters because
// peers advertise what this returns: a peer that claimed an image it cannot
// serve would send the next node straight to a failed pull.
//
// The store is the only source of truth. There is no second copy of the image
// and no separate availability database, so availability survives an agent
// restart for free, because the store's tag index is already persisted.
package images

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"wayfinder/internal/oci"
	"wayfinder/internal/oci/content"
)

// ErrNotAvailable means the reference cannot be resolved, or the content behind
// it is not completely present. Callers distinguish "we have never heard of it"
// from "we know about it but it is incomplete" with Complete on the Record.
var ErrNotAvailable = errors.New("image is not available in the local content store")

// Record is one locally available image. It is the unit of advertisement: a
// peer publishes these, and a remote node matches on Reference or Digest.
type Record struct {
	// Reference is the canonical "repository:tag" form, which is what a peer
	// matches a request against.
	Reference string `json:"reference"`
	// Repository and Tag are the split components, for callers that need them.
	Repository string `json:"repository"`
	Tag        string `json:"tag,omitempty"`
	// Digest is the manifest digest, which is the image's immutable identity.
	Digest string `json:"digest"`
	// MediaType and SizeBytes describe the manifest itself.
	MediaType string `json:"media_type"`
	SizeBytes int64  `json:"size_bytes"`
	// ConfigDigest and LayerDigests let a consumer check a peer's claim
	// without transferring anything, and make the advertisement self-describing.
	ConfigDigest string   `json:"config_digest"`
	LayerDigests []string `json:"layer_digests,omitempty"`
	// Complete reports whether the manifest, its config and every layer are
	// present and verified. Only a complete image may be advertised.
	Complete bool `json:"complete"`
	// Missing lists the digests that are absent, and is only populated when
	// Complete is false. It makes a partial store diagnosable rather than
	// silently unavailable.
	Missing []string `json:"missing,omitempty"`
}

// Catalog reads image availability out of a content store.
type Catalog struct {
	store *content.Store
}

// NewCatalog returns a Catalog over store. A nil store is rejected so that
// availability can never be silently reported as "nothing available" because of
// a wiring mistake.
func NewCatalog(store *content.Store) (*Catalog, error) {
	if store == nil {
		return nil, errors.New("images catalog requires a content store")
	}
	return &Catalog{store: store}, nil
}

// Store exposes the underlying content store.
func (c *Catalog) Store() *content.Store { return c.store }

// List returns every tagged image in the store, complete or not, sorted by
// reference. Partial images are included rather than filtered out so that an
// operator can see that an import half-finished.
func (c *Catalog) List() ([]Record, error) {
	tags := c.store.Tags()
	records := make([]Record, 0, len(tags))
	for key := range tags {
		// The tag index is keyed "repository:tag" with no registry component, so
		// the existing reference parser splits it correctly and this does not
		// reimplement reference handling.
		reference, err := oci.ParseReference(key)
		if err != nil {
			// A tag the parser rejects is not something this catalog can
			// advertise or resolve, so it is skipped rather than failing the
			// whole listing.
			continue
		}
		record, err := c.describe(reference)
		if err != nil {
			continue
		}
		records = append(records, record)
	}
	sort.Slice(records, func(i, j int) bool { return records[i].Reference < records[j].Reference })
	return records, nil
}

// ListComplete returns only the images whose content is fully present and
// verified. This is what an agent advertises.
func (c *Catalog) ListComplete() ([]Record, error) {
	all, err := c.List()
	if err != nil {
		return nil, err
	}
	complete := make([]Record, 0, len(all))
	for _, record := range all {
		if record.Complete {
			complete = append(complete, record)
		}
	}
	return complete, nil
}

// Resolve describes the image named by a reference. The reference may be a
// "repository:tag" tag, a "repository@sha256:..." pinned reference, or a bare
// manifest digest. It returns ErrNotAvailable when the reference cannot be
// resolved at all.
func (c *Catalog) Resolve(reference string) (Record, error) {
	trimmed := strings.TrimSpace(reference)

	// A bare manifest digest has to be detected before reference parsing,
	// because oci.ParseReference reads "sha256:849c..." as the repository
	// "sha256" with a 64-character hexadecimal tag. ParseDigest is strict about
	// the algorithm and the encoded length, so it cannot misfire on a real
	// repository:tag form.
	if digest, err := oci.ParseDigest(trimmed); err == nil {
		return c.describeByDigest(digest)
	}

	parsed, err := oci.ParseReference(trimmed)
	if err != nil {
		return Record{}, fmt.Errorf("parse image reference %q: %w", reference, err)
	}
	record, err := c.describe(parsed)
	if err != nil {
		return Record{}, err
	}
	return record, nil
}

// Has reports whether the reference resolves to a completely available image.
// An image that is present but incomplete is reported as not available, because
// offering it would fail at pull time.
func (c *Catalog) Has(reference string) bool {
	record, err := c.Resolve(reference)
	return err == nil && record.Complete
}

// ResolveDigest returns the manifest digest for a reference, or the zero digest
// when the image is not available.
func (c *Catalog) ResolveDigest(reference string) oci.Digest {
	record, err := c.Resolve(reference)
	if err != nil || !record.Complete {
		return ""
	}
	parsed, err := oci.ParseDigest(record.Digest)
	if err != nil {
		return ""
	}
	return parsed
}

// HasDigest reports whether a manifest digest is fully present. This is how a
// digest-pinned request is answered.
func (c *Catalog) HasDigest(digest oci.Digest) bool {
	if digest.IsZero() {
		return false
	}
	record, err := c.describeByDigest(digest)
	return err == nil && record.Complete
}

// describe builds a Record for a reference, marking it incomplete when any
// referenced blob is missing.
func (c *Catalog) describe(reference oci.Reference) (Record, error) {
	descriptor, err := c.store.ResolveDescriptor(reference.Repository, reference.ReferenceValue())
	if err != nil {
		if errors.Is(err, content.ErrNotFound) {
			return Record{}, fmt.Errorf("%w: %s", ErrNotAvailable, reference)
		}
		return Record{}, fmt.Errorf("resolve %s: %w", reference, err)
	}
	record, err := c.describeDescriptor(descriptor)
	if err != nil {
		return Record{}, err
	}
	record.Repository = reference.Repository
	record.Tag = reference.Tag
	record.Reference = reference.Name()
	if reference.Tag != "" {
		record.Reference = reference.Repository + ":" + reference.Tag
	}
	return record, nil
}

// describeByDigest builds a Record for a manifest digest.
func (c *Catalog) describeByDigest(digest oci.Digest) (Record, error) {
	descriptor, err := c.store.Stat(digest)
	if err != nil {
		if errors.Is(err, content.ErrNotFound) {
			return Record{}, fmt.Errorf("%w: %s", ErrNotAvailable, digest)
		}
		return Record{}, fmt.Errorf("stat %s: %w", digest, err)
	}
	record, err := c.describeDescriptor(descriptor)
	if err != nil {
		return Record{}, err
	}
	record.Reference = digest.String()
	return record, nil
}

// describeDescriptor walks a manifest and confirms every blob it references is
// present. The manifest itself is read with verification enabled, so a manifest
// whose bytes no longer match its address is reported as incomplete rather than
// trusted.
func (c *Catalog) describeDescriptor(descriptor oci.Descriptor) (Record, error) {
	record := Record{
		Digest:    descriptor.Digest.String(),
		MediaType: descriptor.MediaType,
		SizeBytes: descriptor.Size,
		Complete:  true,
	}

	manifestBytes, err := c.store.ReadAll(descriptor.Digest, true)
	if err != nil {
		record.Complete = false
		record.Missing = []string{descriptor.Digest.String()}
		return record, nil
	}

	manifest, err := oci.ParseAndVerifyManifest(manifestBytes, descriptor.Digest)
	if err != nil {
		// Content that does not parse is not an image this node can serve.
		record.Complete = false
		record.Missing = []string{descriptor.Digest.String()}
		return record, nil
	}

	config := manifest.ConfigDescriptor()
	record.ConfigDigest = config.Digest.String()
	if err := c.require(config.Digest); err != nil {
		record.Complete = false
		record.Missing = append(record.Missing, config.Digest.String())
	}

	for _, layer := range manifest.LayerDescriptors() {
		record.LayerDigests = append(record.LayerDigests, layer.Digest.String())
		if err := c.require(layer.Digest); err != nil {
			record.Complete = false
			record.Missing = append(record.Missing, layer.Digest.String())
		}
	}
	return record, nil
}

// require reports an error when a digest is not present in the store.
func (c *Catalog) require(digest oci.Digest) error {
	if digest.IsZero() {
		return errors.New("descriptor has no digest")
	}
	if _, err := c.store.Stat(digest); err != nil {
		return err
	}
	return nil
}
