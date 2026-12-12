package oci

import (
	"encoding/json"
	"fmt"
)

// SchemaVersion is the manifest schema version. OCI and Docker schema 2 both
// use 2.
const SchemaVersion = 2

// Manifest is a single-platform OCI or Docker schema 2 image manifest: exactly
// one config blob and zero or more layer blobs.
type Manifest struct {
	SchemaVersion int               `json:"schemaVersion"`
	MediaType     string            `json:"mediaType,omitempty"`
	ArtifactType  string            `json:"artifactType,omitempty"`
	Config        Descriptor        `json:"config"`
	Layers        []Descriptor      `json:"layers"`
	Subject       *Descriptor       `json:"subject,omitempty"`
	Annotations   map[string]string `json:"annotations,omitempty"`
}

// ConfigDescriptor returns the descriptor of the image config blob.
func (m *Manifest) ConfigDescriptor() Descriptor { return m.Config }

// LayerDescriptors returns the descriptors of every layer, in order. Layers are
// applied in this order when the root filesystem is assembled, so the order is
// significant and is preserved exactly as stored.
func (m *Manifest) LayerDescriptors() []Descriptor { return m.Layers }

// Validate checks the manifest for structural problems that would make a
// container runtime reject it.
func (m *Manifest) Validate() error {
	if m.SchemaVersion != SchemaVersion {
		return fmt.Errorf("manifest schemaVersion is %d, want %d", m.SchemaVersion, SchemaVersion)
	}
	if m.MediaType != "" && !IsManifestMediaType(m.MediaType) {
		return fmt.Errorf("manifest mediaType %q is not a single-platform manifest type", m.MediaType)
	}
	if err := m.Config.Validate(); err != nil {
		return fmt.Errorf("config descriptor: %w", err)
	}
	if !IsConfigMediaType(m.Config.MediaType) {
		return fmt.Errorf("config mediaType %q is not an image config type", m.Config.MediaType)
	}
	for i, layer := range m.Layers {
		if err := layer.Validate(); err != nil {
			return fmt.Errorf("layer %d: %w", i, err)
		}
	}
	return nil
}

// Marshal serializes the manifest to the exact bytes whose digest is the image
// digest. Callers must persist these bytes verbatim; re-serializing a parsed
// manifest must reproduce the same digest.
func (m *Manifest) Marshal() ([]byte, error) {
	encoded, err := json.Marshal(m)
	if err != nil {
		return nil, fmt.Errorf("marshal manifest: %w", err)
	}
	return encoded, nil
}

// Digest returns the content digest of the serialized manifest.
func (m *Manifest) Digest() (Digest, error) {
	encoded, err := m.Marshal()
	if err != nil {
		return "", err
	}
	return DigestOf(encoded), nil
}

// UnmarshalManifest parses manifest bytes. It verifies the structure but cannot
// verify the digest, because the caller may not know the expected digest yet;
// use VerifyDigest for that.
func UnmarshalManifest(encoded []byte) (*Manifest, error) {
	var manifest Manifest
	if err := json.Unmarshal(encoded, &manifest); err != nil {
		return nil, fmt.Errorf("parse manifest: %w", err)
	}
	return &manifest, nil
}

// ParseAndVerifyManifest parses manifest bytes and checks that the bytes really
// hash to expectedDigest. This is the check that stops a mirror from serving a
// manifest that does not match the digest the runtime asked for.
func ParseAndVerifyManifest(encoded []byte, expectedDigest Digest) (*Manifest, error) {
	if err := expectedDigest.Verify(encoded); err != nil {
		return nil, err
	}
	manifest, err := UnmarshalManifest(encoded)
	if err != nil {
		return nil, err
	}
	if err := manifest.Validate(); err != nil {
		return nil, err
	}
	return manifest, nil
}

// Index is a multi-platform image index. It is declared so that such content
// can be recognised and reported, but parsing and serving indexes is
// deliberately out of scope for this foundation.
type Index struct {
	SchemaVersion int               `json:"schemaVersion"`
	MediaType     string            `json:"mediaType,omitempty"`
	Manifests     []Descriptor      `json:"manifests"`
	Annotations   map[string]string `json:"annotations,omitempty"`
}
