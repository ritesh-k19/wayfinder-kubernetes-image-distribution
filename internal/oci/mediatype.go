package oci

// Media types Wayfinder understands. Docker's v2 schema 2 media types are
// included because containerd and older runtimes still negotiate them, and a
// pull-through mirror that only speaks OCI media types would fail against some
// clients.
const (
	// OCI types.
	MediaTypeOCIManifest = "application/vnd.oci.image.manifest.v1+json"
	MediaTypeOCIIndex    = "application/vnd.oci.image.index.v1+json"
	MediaTypeOCIConfig   = "application/vnd.oci.image.config.v1+json"
	MediaTypeOCILayer    = "application/vnd.oci.image.layer.v1.tar+gzip"
	MediaTypeOCIEmpty    = "application/vnd.oci.empty.v1+json"

	// Docker schema 2 types.
	MediaTypeDockerManifest     = "application/vnd.docker.distribution.manifest.v2+json"
	MediaTypeDockerManifestList = "application/vnd.docker.distribution.manifest.list.v2+json"
	MediaTypeDockerConfig       = "application/vnd.docker.container.image.v1+json"
	MediaTypeDockerLayerGzip    = "application/vnd.docker.image.rootfs.diff.tar.gzip"
	MediaTypeDockerForeign      = "application/vnd.docker.image.rootfs.foreign.diff.tar.gzip"

	// MediaTypeOctetStream is what a registry returns for a blob GET when the
	// client did not negotiate a specific blob media type.
	MediaTypeOctetStream = "application/octet-stream"
)

// IsManifestMediaType reports whether a media type identifies a single
// (non-index) manifest.
func IsManifestMediaType(mediaType string) bool {
	switch mediaType {
	case MediaTypeOCIManifest, MediaTypeDockerManifest:
		return true
	default:
		return false
	}
}

// IsIndexMediaType reports whether a media type identifies a multi-platform
// index. Indexes are declared here so they can be detected and rejected
// explicitly rather than being served as if they were single-platform
// manifests.
func IsIndexMediaType(mediaType string) bool {
	switch mediaType {
	case MediaTypeOCIIndex, MediaTypeDockerManifestList:
		return true
	default:
		return false
	}
}

// IsConfigMediaType reports whether a media type identifies an image config
// blob.
func IsConfigMediaType(mediaType string) bool {
	switch mediaType {
	case MediaTypeOCIConfig, MediaTypeDockerConfig:
		return true
	default:
		return false
	}
}
