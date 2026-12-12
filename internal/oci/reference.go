package oci

import (
	"fmt"
	"strings"
)

// DefaultTag is the tag assumed when a reference names only a repository.
const DefaultTag = "latest"

// Reference is a parsed image reference in the familiar
// [registry/]repository[:tag][@digest] form.
//
// The registry host is split out only when it is unambiguous: a leading
// component is treated as a registry when it contains a dot or a port, or when
// it is exactly "localhost". This is the same rule containerd's own reference
// parser uses, so a request path such as /v2/library/ubuntu/manifests/latest
// resolves to repository "library/ubuntu" and tag "latest".
type Reference struct {
	Registry   string
	Repository string
	Tag        string
	Digest     Digest
}

// ParseReference parses an image reference.
func ParseReference(value string) (Reference, error) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return Reference{}, fmt.Errorf("image reference is empty")
	}
	if strings.ContainsAny(trimmed, " \t\n") {
		return Reference{}, fmt.Errorf("image reference %q contains whitespace", value)
	}

	reference := Reference{}

	remainder := trimmed
	if before, after, found := strings.Cut(remainder, "@"); found {
		digest, err := ParseDigest(after)
		if err != nil {
			return Reference{}, fmt.Errorf("image reference %q: %w", value, err)
		}
		reference.Digest = digest
		remainder = before
	}

	// A colon is a tag separator only when it appears after the last slash;
	// otherwise it is the registry's port.
	if colon := strings.LastIndex(remainder, ":"); colon > strings.LastIndex(remainder, "/") {
		tag := remainder[colon+1:]
		if tag == "" {
			return Reference{}, fmt.Errorf("image reference %q has an empty tag", value)
		}
		if !isValidTag(tag) {
			return Reference{}, fmt.Errorf("image reference %q has an invalid tag %q", value, tag)
		}
		reference.Tag = tag
		remainder = remainder[:colon]
	}

	if remainder == "" {
		return Reference{}, fmt.Errorf("image reference %q has no repository", value)
	}

	parts := strings.Split(remainder, "/")
	if len(parts) > 1 && isRegistryComponent(parts[0]) {
		reference.Registry = parts[0]
		parts = parts[1:]
	}
	reference.Repository = strings.Join(parts, "/")
	if err := validateRepository(reference.Repository); err != nil {
		return Reference{}, fmt.Errorf("image reference %q: %w", value, err)
	}

	if reference.Tag == "" && reference.Digest.IsZero() {
		reference.Tag = DefaultTag
	}
	return reference, nil
}

// isRegistryComponent reports whether a leading path component names a
// registry host rather than the first element of a repository path.
func isRegistryComponent(component string) bool {
	return component == "localhost" || strings.Contains(component, ".") || strings.Contains(component, ":")
}

func isValidTag(tag string) bool {
	if len(tag) > 128 {
		return false
	}
	for i, r := range tag {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		case r == '_' || r == '.' || r == '-':
		default:
			return false
		}
		_ = i
	}
	return true
}

func validateRepository(repository string) error {
	if repository == "" {
		return fmt.Errorf("repository is empty")
	}
	for _, element := range strings.Split(repository, "/") {
		if element == "" {
			return fmt.Errorf("repository %q has an empty path element", repository)
		}
		for _, r := range element {
			switch {
			case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			case r == '.' || r == '_' || r == '-':
			default:
				return fmt.Errorf("repository %q contains an invalid character %q", repository, string(r))
			}
		}
	}
	return nil
}

// Name returns the repository without any registry, tag, or digest.
func (r Reference) Name() string { return r.Repository }

// ReferenceValue returns the tag or digest string used in a registry URL path.
// A digest reference takes precedence, matching the distribution specification.
func (r Reference) ReferenceValue() string {
	if !r.Digest.IsZero() {
		return r.Digest.String()
	}
	if r.Tag != "" {
		return r.Tag
	}
	return DefaultTag
}

// String returns the canonical reference.
func (r Reference) String() string {
	var builder strings.Builder
	if r.Registry != "" {
		builder.WriteString(r.Registry)
		builder.WriteString("/")
	}
	builder.WriteString(r.Repository)
	if r.Tag != "" {
		builder.WriteString(":")
		builder.WriteString(r.Tag)
	}
	if !r.Digest.IsZero() {
		builder.WriteString("@")
		builder.WriteString(r.Digest.String())
	}
	return builder.String()
}

// WithTag returns a copy of the reference pointing at a specific tag.
func (r Reference) WithTag(tag string) Reference {
	reference := r
	reference.Tag = tag
	reference.Digest = ""
	return reference
}

// WithDigest returns a copy of the reference pinned to a digest.
func (r Reference) WithDigest(digest Digest) Reference {
	reference := r
	reference.Digest = digest
	return reference
}

// IsTag reports whether the reference is resolved by tag.
func (r Reference) IsTag() bool { return r.Digest.IsZero() && r.Tag != "" }

// IsDigest reports whether the reference is resolved by digest.
func (r Reference) IsDigest() bool { return !r.Digest.IsZero() }
