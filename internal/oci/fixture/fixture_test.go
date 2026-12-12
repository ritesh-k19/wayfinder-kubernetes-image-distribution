package fixture

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"testing"

	"wayfinder/internal/oci"
)

// layerEntry is one file read back out of the fixture layer.
type layerEntry struct {
	header *tar.Header
	body   []byte
}

// readLayer decompresses the fixture layer and returns its entries by name.
func readLayer(t *testing.T, image *Image) map[string]layerEntry {
	t.Helper()
	entries := map[string]layerEntry{}

	reader, err := gzip.NewReader(bytes.NewReader(image.LayerBytes[0]))
	if err != nil {
		t.Fatalf("layer is not a gzip stream: %v", err)
	}
	defer reader.Close()

	archive := tar.NewReader(reader)
	for {
		header, err := archive.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("read tar: %v", err)
		}
		body, err := io.ReadAll(archive)
		if err != nil {
			t.Fatalf("read tar entry %s: %v", header.Name, err)
		}
		entries[header.Name] = layerEntry{header: header, body: body}
	}
	return entries
}

func TestFixtureIsDeterministic(t *testing.T) {
	first, err := Build()
	if err != nil {
		t.Fatalf("Build() error = %v", err)
	}
	second, err := Build()
	if err != nil {
		t.Fatalf("Build() (second) error = %v", err)
	}

	if first.Manifest.Digest != second.Manifest.Digest {
		t.Fatalf("manifest digest is not deterministic: %s vs %s", first.Manifest.Digest, second.Manifest.Digest)
	}
	if first.Config.Digest != second.Config.Digest {
		t.Fatalf("config digest is not deterministic: %s vs %s", first.Config.Digest, second.Config.Digest)
	}
	if len(first.Layers) != len(second.Layers) {
		t.Fatalf("layer count differs: %d vs %d", len(first.Layers), len(second.Layers))
	}
	for i := range first.Layers {
		if first.Layers[i].Digest != second.Layers[i].Digest {
			t.Fatalf("layer %d digest is not deterministic: %s vs %s",
				i, first.Layers[i].Digest, second.Layers[i].Digest)
		}
	}
}

func TestFixtureChainIsInternallyConsistent(t *testing.T) {
	image, err := Build()
	if err != nil {
		t.Fatalf("Build() error = %v", err)
	}

	// manifest digest must be the digest of the exact manifest bytes
	if err := image.Manifest.Digest.Verify(image.ManifestBytes); err != nil {
		t.Fatalf("manifest bytes do not match the manifest digest: %v", err)
	}
	// config descriptor must match the config bytes
	if err := image.Config.Digest.Verify(image.ConfigBytes); err != nil {
		t.Fatalf("config bytes do not match the config descriptor: %v", err)
	}
	// each layer descriptor must match the layer bytes
	for i, layer := range image.Layers {
		if err := layer.Digest.Verify(image.LayerBytes[i]); err != nil {
			t.Fatalf("layer %d bytes do not match the descriptor: %v", i, err)
		}
	}

	// parsing the manifest must yield the same config and layer digests
	parsed, err := oci.ParseAndVerifyManifest(image.ManifestBytes, image.Manifest.Digest)
	if err != nil {
		t.Fatalf("ParseAndVerifyManifest() error = %v", err)
	}
	if parsed.ConfigDescriptor().Digest != image.Config.Digest {
		t.Fatalf("manifest config digest = %s, want %s", parsed.ConfigDescriptor().Digest, image.Config.Digest)
	}
	if len(parsed.LayerDescriptors()) != len(image.Layers) {
		t.Fatalf("manifest layers = %d, want %d", len(parsed.LayerDescriptors()), len(image.Layers))
	}
	for i, layer := range parsed.LayerDescriptors() {
		if layer.Digest != image.Layers[i].Digest {
			t.Fatalf("layer %d digest = %s, want %s", i, layer.Digest, image.Layers[i].Digest)
		}
	}

	if image.Reference.Name() != Repository {
		t.Fatalf("reference name = %q, want %q", image.Reference.Name(), Repository)
	}
	if image.Reference.Tag != Tag {
		t.Fatalf("reference tag = %q, want %q", image.Reference.Tag, Tag)
	}
}

func TestFixtureConfigIsValidJSONWithDiffID(t *testing.T) {
	image, err := Build()
	if err != nil {
		t.Fatalf("Build() error = %v", err)
	}
	if len(image.ConfigBytes) == 0 {
		t.Fatal("config blob is empty")
	}
	// The config must be parseable JSON and carry a rootfs diff_id.
	if image.ConfigBytes[0] != '{' {
		t.Fatal("config blob does not look like JSON")
	}
	if !containsAll(image.ConfigBytes, []byte("rootfs"), []byte("diff_ids"), []byte("architecture"), []byte("os")) {
		t.Fatal("config blob is missing required OCI image config fields")
	}
	if image.Config.MediaType != oci.MediaTypeOCIConfig {
		t.Fatalf("config media type = %q", image.Config.MediaType)
	}
	if len(image.Layers) < 1 {
		t.Fatal("fixture must contain at least one layer")
	}
}

// TestFixtureLayerShipsARunnableExecutable is the regression test for the
// defect that made the fixture pullable but not runnable: the layer carried no
// executable, so containerd unpacked the image and then failed at exec.
func TestFixtureLayerShipsARunnableExecutable(t *testing.T) {
	image, err := Build()
	if err != nil {
		t.Fatalf("Build() error = %v", err)
	}
	entries := readLayer(t, image)

	entry, ok := entries[ExecutablePath]
	if !ok {
		names := make([]string, 0, len(entries))
		for name := range entries {
			names = append(names, name)
		}
		t.Fatalf("layer does not contain %s; it contains %v", ExecutablePath, names)
	}
	if entry.header.Typeflag != tar.TypeReg {
		t.Fatalf("%s has typeflag %q, want a regular file (%q)",
			ExecutablePath, entry.header.Typeflag, tar.TypeReg)
	}
	if entry.header.Mode != ExecutableMode {
		t.Fatalf("%s mode = %#o, want %#o so runc can exec it",
			ExecutablePath, entry.header.Mode, ExecutableMode)
	}
	if entry.header.Mode&0o111 == 0 {
		t.Fatalf("%s has no execute bit (mode %#o)", ExecutablePath, entry.header.Mode)
	}
	if len(entry.body) == 0 {
		t.Fatalf("%s is empty", ExecutablePath)
	}
	if !bytes.HasPrefix(entry.body, []byte{0x7f, 'E', 'L', 'F'}) {
		t.Fatalf("%s does not start with the ELF magic; got % x", ExecutablePath, entry.body[:4])
	}
	// The documentation files must still be present and must not have become
	// executable.
	for _, name := range []string{"etc/wayfinder-fixture", "usr/share/doc/wayfinder/README"} {
		other, ok := entries[name]
		if !ok {
			t.Fatalf("layer is missing %s", name)
		}
		if other.header.Mode != 0o644 {
			t.Fatalf("%s mode = %#o, want 0644", name, other.header.Mode)
		}
	}
}

// TestFixtureConfigRunsTheExecutable checks that the image config's entry point
// names the file the layer actually ships, and nothing else. A mismatch between
// these two is exactly what produced "exec: /bin/sh: no such file".
func TestFixtureConfigRunsTheExecutable(t *testing.T) {
	image, err := Build()
	if err != nil {
		t.Fatalf("Build() error = %v", err)
	}

	var config struct {
		Architecture string `json:"architecture"`
		OS           string `json:"os"`
		Config       struct {
			Cmd        []string `json:"Cmd"`
			Entrypoint []string `json:"Entrypoint"`
			WorkingDir string   `json:"WorkingDir"`
		} `json:"config"`
		RootFS struct {
			DiffIDs []string `json:"diff_ids"`
		} `json:"rootfs"`
	}
	if err := json.Unmarshal(image.ConfigBytes, &config); err != nil {
		t.Fatalf("config blob is not valid JSON: %v", err)
	}

	if len(config.Config.Entrypoint) != 0 {
		t.Fatalf("config declares Entrypoint %v; the fixture relies on Cmd alone",
			config.Config.Entrypoint)
	}
	if len(config.Config.Cmd) != 1 {
		t.Fatalf("config Cmd = %v, want exactly one entry", config.Config.Cmd)
	}
	want := "/" + ExecutablePath
	if config.Config.Cmd[0] != want {
		t.Fatalf("config Cmd = %q, want %q", config.Config.Cmd[0], want)
	}

	// The payload is a linux/amd64 binary, so the image must declare that
	// platform or a runtime will refuse to schedule it on these nodes.
	if config.Architecture != Architecture || config.OS != OS {
		t.Fatalf("config platform = %s/%s, want %s/%s",
			config.OS, config.Architecture, OS, Architecture)
	}
	if config.Config.WorkingDir != "/" {
		t.Fatalf("config WorkingDir = %q, want /", config.Config.WorkingDir)
	}

	// The payload lives at the root of the layer, so the absolute Cmd path has
	// to resolve to the layer-relative tar path.
	entries := readLayer(t, image)
	if _, ok := entries[config.Config.Cmd[0][1:]]; !ok {
		t.Fatalf("Cmd points at %q but the layer does not contain it; layer has %v",
			config.Config.Cmd[0], keysOf(entries))
	}
}

// TestFixtureUncompressedLayerIsTheDiffID ties the runnable payload to the
// declared diff_id, so a payload that somehow escaped the hashed tar would be
// caught here rather than by a container runtime.
func TestFixtureUncompressedLayerIsTheDiffID(t *testing.T) {
	image, err := Build()
	if err != nil {
		t.Fatalf("Build() error = %v", err)
	}
	reader, err := gzip.NewReader(bytes.NewReader(image.LayerBytes[0]))
	if err != nil {
		t.Fatalf("layer is not a gzip stream: %v", err)
	}
	uncompressed, err := io.ReadAll(reader)
	reader.Close()
	if err != nil {
		t.Fatalf("decompress layer: %v", err)
	}

	digest := oci.DigestOf(uncompressed)
	var config struct {
		RootFS struct {
			DiffIDs []string `json:"diff_ids"`
		} `json:"rootfs"`
	}
	if err := json.Unmarshal(image.ConfigBytes, &config); err != nil {
		t.Fatalf("config blob is not valid JSON: %v", err)
	}
	if len(config.RootFS.DiffIDs) != 1 {
		t.Fatalf("config declares %d diff_ids, want 1", len(config.RootFS.DiffIDs))
	}
	if config.RootFS.DiffIDs[0] != digest.String() {
		t.Fatalf("diff_id = %s, want the digest of the uncompressed layer %s",
			config.RootFS.DiffIDs[0], digest)
	}

	// And the payload must actually be inside that hashed tar.
	if !bytes.Contains(uncompressed, []byte{0x7f, 'E', 'L', 'F'}) {
		t.Fatal("the uncompressed layer does not contain an ELF payload")
	}
	if !bytes.Contains(uncompressed, []byte(Greeting)) {
		t.Fatal("the uncompressed layer does not contain the greeting")
	}
}

func keysOf(entries map[string]layerEntry) []string {
	names := make([]string, 0, len(entries))
	for name := range entries {
		names = append(names, name)
	}
	return names
}

func containsAll(haystack []byte, needles ...[]byte) bool {
	for _, needle := range needles {
		found := false
		for i := 0; i+len(needle) <= len(haystack); i++ {
			if string(haystack[i:i+len(needle)]) == string(needle) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}
