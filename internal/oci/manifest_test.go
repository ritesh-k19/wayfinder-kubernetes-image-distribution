package oci

import (
	"encoding/json"
	"strings"
	"testing"
)

func validManifest() Manifest {
	return Manifest{
		SchemaVersion: SchemaVersion,
		MediaType:     MediaTypeOCIManifest,
		Config: Descriptor{
			MediaType: MediaTypeOCIConfig,
			Digest:    DigestOf([]byte("config")),
			Size:      6,
		},
		Layers: []Descriptor{
			{MediaType: MediaTypeOCILayer, Digest: DigestOf([]byte("layer")), Size: 5},
		},
	}
}

func TestManifestValidateAcceptsSinglePlatform(t *testing.T) {
	manifest := validManifest()
	if err := manifest.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
	if len(manifest.LayerDescriptors()) != 1 {
		t.Fatalf("LayerDescriptors() = %d, want 1", len(manifest.LayerDescriptors()))
	}
	if manifest.ConfigDescriptor().MediaType != MediaTypeOCIConfig {
		t.Fatalf("ConfigDescriptor().MediaType = %q", manifest.ConfigDescriptor().MediaType)
	}
}

func TestManifestValidateRejectsBadInput(t *testing.T) {
	cases := map[string]func(*Manifest){
		"wrong schema version": func(m *Manifest) { m.SchemaVersion = 1 },
		"index media type":     func(m *Manifest) { m.MediaType = MediaTypeOCIIndex },
		"config missing type":  func(m *Manifest) { m.Config.MediaType = "" },
		"config wrong type":    func(m *Manifest) { m.Config.MediaType = MediaTypeOCILayer },
		"config bad digest":    func(m *Manifest) { m.Config.Digest = "sha256:zz" },
		"layer bad digest":     func(m *Manifest) { m.Layers[0].Digest = "" },
		"negative size":        func(m *Manifest) { m.Layers[0].Size = -1 },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			manifest := validManifest()
			mutate(&manifest)
			if err := manifest.Validate(); err == nil {
				t.Fatal("Validate() should have failed")
			}
		})
	}
}

func TestManifestMarshalRoundTrip(t *testing.T) {
	original := validManifest()
	original.Annotations = map[string]string{"z": "last", "a": "first"}

	encoded, err := original.Marshal()
	if err != nil {
		t.Fatalf("Marshal() error = %v", err)
	}

	parsed, err := UnmarshalManifest(encoded)
	if err != nil {
		t.Fatalf("UnmarshalManifest() error = %v", err)
	}
	if err := parsed.Validate(); err != nil {
		t.Fatalf("parsed manifest is invalid: %v", err)
	}
	if parsed.Config.Digest != original.Config.Digest {
		t.Fatalf("config digest = %s, want %s", parsed.Config.Digest, original.Config.Digest)
	}
	if len(parsed.Layers) != 1 || parsed.Layers[0].Digest != original.Layers[0].Digest {
		t.Fatalf("layers did not round trip: %+v", parsed.Layers)
	}
	if parsed.Annotations["a"] != "first" {
		t.Fatalf("annotations did not round trip: %+v", parsed.Annotations)
	}

	// The digest of the serialized bytes must equal the digest of a
	// re-serialization, because the registry serves the stored bytes verbatim.
	again, err := parsed.Marshal()
	if err != nil {
		t.Fatalf("second Marshal() error = %v", err)
	}
	if DigestOf(encoded) != DigestOf(again) {
		t.Fatalf("re-serialization changed the digest: %s vs %s", DigestOf(encoded), DigestOf(again))
	}
}

func TestManifestDigestMatchesStoredBytes(t *testing.T) {
	manifest := validManifest()
	digest, err := manifest.Digest()
	if err != nil {
		t.Fatalf("Digest() error = %v", err)
	}
	encoded, _ := manifest.Marshal()
	if DigestOf(encoded) != digest {
		t.Fatalf("Digest() = %s but bytes hash to %s", digest, DigestOf(encoded))
	}
}

func TestParseAndVerifyManifest(t *testing.T) {
	manifest := validManifest()
	encoded, _ := manifest.Marshal()
	digest := DigestOf(encoded)

	parsed, err := ParseAndVerifyManifest(encoded, digest)
	if err != nil {
		t.Fatalf("ParseAndVerifyManifest() error = %v", err)
	}
	if parsed.Config.Digest != manifest.Config.Digest {
		t.Fatal("config digest changed through verification")
	}

	// A digest that does not match the bytes must be rejected.
	if _, err := ParseAndVerifyManifest(encoded, DigestOf([]byte("other"))); err == nil {
		t.Fatal("ParseAndVerifyManifest accepted a mismatched digest")
	}

	// Structurally invalid content must be rejected even when the digest
	// matches the bytes. An empty layer list is NOT invalid: OCI permits
	// scratch-style images, so schemaVersion is used as the invalid field.
	invalid := []byte(`{"schemaVersion":1,"mediaType":"` + MediaTypeOCIManifest +
		`","config":{"mediaType":"` + MediaTypeOCIConfig +
		`","digest":"sha256:` + strings.Repeat("0", 64) + `","size":1},"layers":[]}`)
	if _, err := ParseAndVerifyManifest(invalid, DigestOf(invalid)); err == nil {
		t.Fatal("ParseAndVerifyManifest accepted an invalid manifest")
	}

	// A manifest with no layers at all must be accepted.
	scratch, err := (&Manifest{
		SchemaVersion: SchemaVersion,
		MediaType:     MediaTypeOCIManifest,
		Config:        Descriptor{MediaType: MediaTypeOCIConfig, Digest: DigestOf([]byte("c")), Size: 1},
		Layers:        []Descriptor{},
	}).Marshal()
	if err != nil {
		t.Fatalf("marshal scratch manifest: %v", err)
	}
	if _, err := ParseAndVerifyManifest(scratch, DigestOf(scratch)); err != nil {
		t.Fatalf("a layerless manifest must be valid, got %v", err)
	}
}

func TestUnmarshalManifestRejectsGarbage(t *testing.T) {
	if _, err := UnmarshalManifest([]byte("not json")); err == nil {
		t.Fatal("UnmarshalManifest accepted non-JSON input")
	}
}

func TestManifestMediaTypeHelpers(t *testing.T) {
	if !IsManifestMediaType(MediaTypeOCIManifest) || !IsManifestMediaType(MediaTypeDockerManifest) {
		t.Fatal("manifest media types not recognised")
	}
	if IsManifestMediaType(MediaTypeOCIIndex) {
		t.Fatal("an index must not be reported as a manifest")
	}
	if !IsIndexMediaType(MediaTypeOCIIndex) || !IsIndexMediaType(MediaTypeDockerManifestList) {
		t.Fatal("index media types not recognised")
	}
	if !IsConfigMediaType(MediaTypeOCIConfig) || !IsConfigMediaType(MediaTypeDockerConfig) {
		t.Fatal("config media types not recognised")
	}
	if IsConfigMediaType(MediaTypeOCILayer) {
		t.Fatal("a layer must not be reported as a config")
	}
}

func TestDescriptorValidate(t *testing.T) {
	good := Descriptor{MediaType: MediaTypeOCILayer, Digest: DigestOf([]byte("x")), Size: 1}
	if err := good.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
	// A descriptor with a platform must name an OS.
	withPlatform := good
	withPlatform.Platform = &Platform{Architecture: "amd64"}
	if err := withPlatform.Validate(); err == nil {
		t.Fatal("Validate() accepted a platform without an OS")
	}
	withPlatform.Platform = &Platform{Architecture: "amd64", OS: "linux"}
	if err := withPlatform.Validate(); err != nil {
		t.Fatalf("Validate() error = %v", err)
	}
}

func TestDescriptorJSONShape(t *testing.T) {
	encoded, err := json.Marshal(Descriptor{MediaType: MediaTypeOCIConfig, Digest: DigestOf([]byte("c")), Size: 1})
	if err != nil {
		t.Fatalf("marshal descriptor: %v", err)
	}
	for _, key := range []string{`"mediaType"`, `"digest"`, `"size"`} {
		if !strings.Contains(string(encoded), key) {
			t.Fatalf("descriptor JSON missing %s: %s", key, encoded)
		}
	}
	// Optional fields must be omitted so the wire format stays minimal.
	if strings.Contains(string(encoded), "platform") {
		t.Fatalf("descriptor JSON should omit an empty platform: %s", encoded)
	}
}
