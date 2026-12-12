package oci

import (
	"strings"
	"testing"
)

func TestParseReferenceCommonForms(t *testing.T) {
	cases := []struct {
		input      string
		registry   string
		repository string
		tag        string
		digest     string
	}{
		{"ubuntu", "", "ubuntu", "latest", ""},
		{"ubuntu:24.04", "", "ubuntu", "24.04", ""},
		{"library/ubuntu:24.04", "", "library/ubuntu", "24.04", ""},
		{"docker.io/library/ubuntu:24.04", "docker.io", "library/ubuntu", "24.04", ""},
		{"registry.k8s.io/pause:3.10", "registry.k8s.io", "pause", "3.10", ""},
		{"127.0.0.1:5000/wayfinder/fixture:v1", "127.0.0.1:5000", "wayfinder/fixture", "v1", ""},
		{"localhost:5000/demo", "localhost:5000", "demo", "latest", ""},
		{"gcr.io/proj/img@sha256:" + strings.Repeat("b", 64), "gcr.io", "proj/img", "", "sha256:" + strings.Repeat("b", 64)},
		{"demo@" + DigestOf([]byte("x")).String(), "", "demo", "", DigestOf([]byte("x")).String()},
	}
	for _, testCase := range cases {
		t.Run(testCase.input, func(t *testing.T) {
			reference, err := ParseReference(testCase.input)
			if err != nil {
				t.Fatalf("ParseReference(%q) error = %v", testCase.input, err)
			}
			if reference.Registry != testCase.registry {
				t.Errorf("Registry = %q, want %q", reference.Registry, testCase.registry)
			}
			if reference.Repository != testCase.repository {
				t.Errorf("Repository = %q, want %q", reference.Repository, testCase.repository)
			}
			if reference.Tag != testCase.tag {
				t.Errorf("Tag = %q, want %q", reference.Tag, testCase.tag)
			}
			if string(reference.Digest) != testCase.digest {
				t.Errorf("Digest = %q, want %q", reference.Digest, testCase.digest)
			}
		})
	}
}

func TestParseReferenceRejectsInvalid(t *testing.T) {
	cases := map[string]string{
		"empty":              "",
		"whitespace only":    "   ",
		"inner whitespace":   "ubuntu 24.04",
		"empty tag":          "ubuntu:",
		"empty repository":   ":24.04",
		"bad digest":         "ubuntu@sha256:zzz",
		"unsupported algo":   "ubuntu@md5:abc",
		"uppercase repo":     "Ubuntu",
		"empty path element": "library//ubuntu",
		"illegal char":       "ubuntu/!bad",
	}
	for name, input := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseReference(input); err == nil {
				t.Fatalf("ParseReference(%q) should have failed", input)
			}
		})
	}
}

func TestReferenceValuePrefersDigest(t *testing.T) {
	digest := DigestOf([]byte("payload"))
	byDigest := Reference{Repository: "demo", Tag: "v1", Digest: digest}
	if got := byDigest.ReferenceValue(); got != digest.String() {
		t.Fatalf("ReferenceValue() = %q, want the digest %q", got, digest)
	}
	byTag := Reference{Repository: "demo", Tag: "v1"}
	if got := byTag.ReferenceValue(); got != "v1" {
		t.Fatalf("ReferenceValue() = %q, want v1", got)
	}
	bare := Reference{Repository: "demo"}
	if got := bare.ReferenceValue(); got != DefaultTag {
		t.Fatalf("ReferenceValue() = %q, want %q", got, DefaultTag)
	}
}

func TestReferenceStringRoundTrip(t *testing.T) {
	for _, input := range []string{
		"ubuntu:24.04",
		"library/ubuntu:24.04",
		"registry.k8s.io/pause:3.10",
		"127.0.0.1:5000/wayfinder/fixture:v1",
	} {
		reference, err := ParseReference(input)
		if err != nil {
			t.Fatalf("ParseReference(%q) error = %v", input, err)
		}
		if got := reference.String(); got != input {
			t.Errorf("String() = %q, want %q", got, input)
		}
	}
}

func TestReferenceHelpers(t *testing.T) {
	reference, err := ParseReference("registry.k8s.io/pause:3.10")
	if err != nil {
		t.Fatalf("ParseReference error = %v", err)
	}
	if reference.Name() != "pause" {
		t.Fatalf("Name() = %q, want pause", reference.Name())
	}
	if !reference.IsTag() || reference.IsDigest() {
		t.Fatalf("IsTag=%v IsDigest=%v, want true/false", reference.IsTag(), reference.IsDigest())
	}
	// WithDigest adds the digest while keeping the tag, which is the valid OCI
	// pinned form name:tag@digest.
	pinned := reference.WithDigest(DigestOf([]byte("x")))
	if !strings.HasPrefix(pinned.String(), "registry.k8s.io/pause:3.10@sha256:") {
		t.Fatalf("WithDigest produced %q", pinned.String())
	}
	if !pinned.IsDigest() || pinned.IsTag() {
		t.Fatalf("IsDigest=%v IsTag=%v, want true/false", pinned.IsDigest(), pinned.IsTag())
	}
	// A pinned reference resolves by digest even though a tag is present.
	if got := pinned.ReferenceValue(); got != pinned.Digest.String() {
		t.Fatalf("ReferenceValue() = %q, want the digest %q", got, pinned.Digest)
	}
	// Applying a tag after a digest must clear the digest.
	if got := pinned.WithTag("3.11").String(); got != "registry.k8s.io/pause:3.11" {
		t.Fatalf("WithTag after WithDigest = %q, want the tag form", got)
	}
}
