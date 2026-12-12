package oci

import "fmt"

// Descriptor is the OCI content descriptor. It is the unit that the container
// runtime resolves: every manifest, config, and layer is addressed by one.
type Descriptor struct {
	MediaType   string            `json:"mediaType"`
	Digest      Digest            `json:"digest"`
	Size        int64             `json:"size"`
	Platform    *Platform         `json:"platform,omitempty"`
	URLs        []string          `json:"urls,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
}

// Platform identifies the OS and architecture a manifest or index entry targets.
type Platform struct {
	Architecture string `json:"architecture"`
	OS           string `json:"os"`
	OSVersion    string `json:"os.version,omitempty"`
	Variant      string `json:"variant,omitempty"`
}

// Validate checks that a descriptor is internally consistent and that its
// digest is well formed.
func (d Descriptor) Validate() error {
	if d.MediaType == "" {
		return errDescriptor("mediaType is required")
	}
	if d.Digest.IsZero() {
		return errDescriptor("digest is required")
	}
	if _, err := ParseDigest(string(d.Digest)); err != nil {
		return errDescriptor("digest is invalid: %v", err)
	}
	if d.Size < 0 {
		return errDescriptor("size must not be negative")
	}
	if d.Platform != nil && d.Platform.OS == "" {
		return errDescriptor("platform.os is required when platform is set")
	}
	return nil
}

// DescriptorError reports an invalid descriptor.
type DescriptorError struct {
	Reason string
}

func (e DescriptorError) Error() string { return "invalid descriptor: " + e.Reason }

func errDescriptor(format string, args ...any) error {
	return DescriptorError{Reason: fmt.Sprintf(format, args...)}
}
