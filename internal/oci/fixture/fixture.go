// Package fixture builds a small, fully deterministic OCI image for tests and
// for running the registry locally.
//
// Determinism matters: the same fixture must always produce the same digests, so
// a test can assert on exact digest values and so a pull-through mirror can be
// reasoned about. Every byte is generated from fixed constants, and the
// compressed layer is produced with a fixed gzip level and no timestamp.
package fixture

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"time"

	"wayfinder/internal/oci"
	"wayfinder/internal/oci/content"
)

const (
	// Repository and Tag are the coordinates the fixture is published under.
	Repository = "wayfinder/fixture"
	Tag        = "v1"

	// Architecture and OS describe the single platform this fixture targets.
	Architecture = "amd64"
	OS           = "linux"
)

// Image is a fully built fixture: the manifest plus the descriptors and bytes of
// everything it references.
type Image struct {
	Reference     oci.Reference
	ManifestBytes []byte
	Manifest      oci.Descriptor
	Config        oci.Descriptor
	Layers        []oci.Descriptor

	// Raw content, kept so a caller can verify the chain without the store.
	ConfigBytes []byte
	LayerBytes  [][]byte
}

// Build produces the deterministic fixture image. It performs no I/O.
func Build() (*Image, error) {
	configBytes, err := buildConfig()
	if err != nil {
		return nil, err
	}
	layerBytes, err := buildLayer()
	if err != nil {
		return nil, err
	}

	configDescriptor := oci.Descriptor{
		MediaType: oci.MediaTypeOCIConfig,
		Digest:    oci.DigestOf(configBytes),
		Size:      int64(len(configBytes)),
	}
	layerDescriptor := oci.Descriptor{
		MediaType: oci.MediaTypeOCILayer,
		Digest:    oci.DigestOf(layerBytes),
		Size:      int64(len(layerBytes)),
	}

	manifest := oci.Manifest{
		SchemaVersion: oci.SchemaVersion,
		MediaType:     oci.MediaTypeOCIManifest,
		Config:        configDescriptor,
		Layers:        []oci.Descriptor{layerDescriptor},
		Annotations: map[string]string{
			"org.opencontainers.image.created": "1970-01-01T00:00:00Z",
			"org.opencontainers.image.title":   "Wayfinder OCI fixture",
		},
	}
	if err := manifest.Validate(); err != nil {
		return nil, fmt.Errorf("fixture manifest is invalid: %w", err)
	}
	manifestBytes, err := manifest.Marshal()
	if err != nil {
		return nil, err
	}

	reference, err := oci.ParseReference(Repository + ":" + Tag)
	if err != nil {
		return nil, fmt.Errorf("fixture reference: %w", err)
	}

	return &Image{
		Reference:     reference,
		ManifestBytes: manifestBytes,
		Manifest: oci.Descriptor{
			MediaType: oci.MediaTypeOCIManifest,
			Digest:    oci.DigestOf(manifestBytes),
			Size:      int64(len(manifestBytes)),
		},
		Config:      configDescriptor,
		Layers:      []oci.Descriptor{layerDescriptor},
		ConfigBytes: configBytes,
		LayerBytes:  [][]byte{layerBytes},
	}, nil
}

// WriteTo stores every blob the fixture references into store and tags the
// manifest. The store is left holding a complete, pullable image.
func (img *Image) WriteTo(store *content.Store) error {
	if _, err := store.Put(img.Config.MediaType, img.ConfigBytes); err != nil {
		return fmt.Errorf("store fixture config: %w", err)
	}
	for i, layer := range img.Layers {
		if _, err := store.Put(layer.MediaType, img.LayerBytes[i]); err != nil {
			return fmt.Errorf("store fixture layer %d: %w", i, err)
		}
	}
	if _, err := store.Put(img.Manifest.MediaType, img.ManifestBytes); err != nil {
		return fmt.Errorf("store fixture manifest: %w", err)
	}
	if err := store.Tag(img.Reference.Name(), img.Reference.Tag, img.Manifest); err != nil {
		return fmt.Errorf("tag fixture manifest: %w", err)
	}
	return nil
}

// Ensure builds the fixture and writes it into store, returning the image.
func Ensure(store *content.Store) (*Image, error) {
	image, err := Build()
	if err != nil {
		return nil, err
	}
	if err := image.WriteTo(store); err != nil {
		return nil, err
	}
	return image, nil
}

// ociConfig is the subset of the OCI image configuration Wayfinder emits. The
// field names follow the OCI image config schema so a container runtime can
// parse it.
type ociConfig struct {
	Created      string         `json:"created"`
	Architecture string         `json:"architecture"`
	OS           string         `json:"os"`
	Config       map[string]any `json:"config"`
	RootFS       rootFS         `json:"rootfs"`
	History      []historyEntry `json:"history"`
}

type rootFS struct {
	Type    string   `json:"type"`
	DiffIDs []string `json:"diff_ids"`
}

type historyEntry struct {
	Created   string `json:"created"`
	CreatedBy string `json:"created_by"`
	Comment   string `json:"comment"`
}

// buildLayer produces a deterministic gzipped tar layer.
func buildLayer() ([]byte, error) {
	tarBytes, err := buildTar()
	if err != nil {
		return nil, err
	}
	compressed, err := gzipDeterministic(tarBytes)
	if err != nil {
		return nil, err
	}
	return compressed, nil
}

// buildTar creates the root filesystem layer: the runnable payload plus two
// documentation files. The payload must come first so that the entry point the
// image config names is present in the layer.
func buildTar() ([]byte, error) {
	executable, err := buildExecutable()
	if err != nil {
		return nil, fmt.Errorf("build fixture payload: %w", err)
	}

	var buffer bytes.Buffer
	writer := tar.NewWriter(&buffer)
	files := []struct {
		name string
		body []byte
		mode int64
	}{
		{ExecutablePath, executable, ExecutableMode},
		{"etc/wayfinder-fixture", []byte("wayfinder oci fixture layer\n"), 0o644},
		{"usr/share/doc/wayfinder/README", []byte("deterministic fixture\n"), 0o644},
	}
	for _, file := range files {
		header := &tar.Header{
			Typeflag: tar.TypeReg,
			Name:     file.name,
			Mode:     file.mode,
			Size:     int64(len(file.body)),
			// A fixed timestamp keeps the archive byte-for-byte stable.
			ModTime: time.Unix(0, 0).UTC(),
			Uname:   "root",
			Gname:   "root",
		}
		if err := writer.WriteHeader(header); err != nil {
			return nil, fmt.Errorf("write tar header %s: %w", file.name, err)
		}
		if _, err := writer.Write(file.body); err != nil {
			return nil, fmt.Errorf("write tar body %s: %w", file.name, err)
		}
	}
	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("close tar: %w", err)
	}
	return buffer.Bytes(), nil
}

// gzipDeterministic compresses data with a fixed level and zeroed header
// fields so the output never varies between runs or Go versions.
func gzipDeterministic(data []byte) ([]byte, error) {
	var buffer bytes.Buffer
	writer, err := gzip.NewWriterLevel(&buffer, gzip.BestSpeed)
	if err != nil {
		return nil, fmt.Errorf("create gzip writer: %w", err)
	}
	// Name, Comment, ModTime and OS are left at their zero values on purpose.
	writer.Name = ""
	writer.Comment = ""
	writer.ModTime = time.Time{}
	if _, err := writer.Write(data); err != nil {
		return nil, fmt.Errorf("gzip write: %w", err)
	}
	if err := writer.Close(); err != nil {
		return nil, fmt.Errorf("gzip close: %w", err)
	}
	return buffer.Bytes(), nil
}

// buildConfig produces the image configuration. The diff_ids entry is the
// digest of the *uncompressed* layer tar, as the OCI spec requires.
func buildConfig() ([]byte, error) {
	tarBytes, err := buildTar()
	if err != nil {
		return nil, err
	}
	config := ociConfig{
		Created:      "1970-01-01T00:00:00Z",
		Architecture: Architecture,
		OS:           OS,
		Config: map[string]any{
			"Env": []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"},
			// Cmd must name the payload that buildTar actually put in the
			// layer, or the image pulls fine and then fails at exec.
			"Cmd":        []string{"/" + ExecutablePath},
			"WorkingDir": "/",
			"Labels":     map[string]string{"org.opencontainers.image.title": "Wayfinder OCI fixture"},
		},
		RootFS: rootFS{
			Type:    "layers",
			DiffIDs: []string{oci.DigestOf(tarBytes).String()},
		},
		History: []historyEntry{{
			Created:   "1970-01-01T00:00:00Z",
			CreatedBy: "wayfinder fixture builder",
			Comment:   "deterministic single-layer fixture with a static runnable payload",
		}},
	}
	encoded, err := json.Marshal(config)
	if err != nil {
		return nil, fmt.Errorf("marshal image config: %w", err)
	}
	return encoded, nil
}
