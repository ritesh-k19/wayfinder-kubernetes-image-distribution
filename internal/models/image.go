package models

// ContainerImage represents an image available in the cluster or registry.
type ContainerImage struct {
	Name      string `json:"name"`
	Tag       string `json:"tag"`
	Digest    string `json:"digest"`
	SizeBytes int64  `json:"size_bytes"`
}

// FullName returns the standard repository:tag representation.
func (img ContainerImage) FullName() string {
	if img.Tag == "" {
		return img.Name
	}
	return img.Name + ":" + img.Tag
}

// SizeMB returns the size in megabytes as float64.
func (img ContainerImage) SizeMB() float64 {
	return float64(img.SizeBytes) / (1024 * 1024)
}
