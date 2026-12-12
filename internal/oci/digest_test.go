package oci

import (
	"bytes"
	"strings"
	"testing"
)

func TestDigestOfKnownContent(t *testing.T) {
	// The sha256 of the empty string is a well-known constant.
	const emptySHA = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
	got := DigestOf(nil)
	if want := Digest("sha256:" + emptySHA); got != want {
		t.Fatalf("DigestOf(nil) = %s, want %s", got, want)
	}
	if got.Algorithm() != "sha256" {
		t.Fatalf("Algorithm() = %q, want sha256", got.Algorithm())
	}
	if got.Encoded() != emptySHA {
		t.Fatalf("Encoded() = %q, want %q", got.Encoded(), emptySHA)
	}
	if got.IsZero() {
		t.Fatal("a computed digest must not report IsZero")
	}
	if Digest("").IsZero() != true {
		t.Fatal("an empty digest must report IsZero")
	}
	if DigestOf([]byte("hello")) == DigestOf([]byte("hellp")) {
		t.Fatal("different content produced the same digest")
	}
}

func TestParseDigestAcceptsValid(t *testing.T) {
	valid := "sha256:" + strings.Repeat("a", 64)
	digest, err := ParseDigest(valid)
	if err != nil {
		t.Fatalf("ParseDigest(%q) error = %v", valid, err)
	}
	if digest.String() != valid {
		t.Fatalf("round trip = %q, want %q", digest, valid)
	}
}

func TestParseDigestRejectsInvalid(t *testing.T) {
	cases := map[string]string{
		"missing algorithm": strings.Repeat("a", 64),
		"unsupported algo":  "md5:" + strings.Repeat("a", 32),
		"too short":         "sha256:" + strings.Repeat("a", 63),
		"too long":          "sha256:" + strings.Repeat("a", 65),
		"uppercase hex":     "sha256:" + strings.Repeat("A", 64),
		"non hex":           "sha256:" + strings.Repeat("z", 64),
		"empty":             "",
		"only colon":        "sha256:",
	}
	for name, value := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := ParseDigest(value); err == nil {
				t.Fatalf("ParseDigest(%q) should have failed", value)
			}
		})
	}
}

func TestDigestVerify(t *testing.T) {
	content := []byte("wayfinder")
	digest := DigestOf(content)
	if err := digest.Verify(content); err != nil {
		t.Fatalf("Verify() error = %v", err)
	}
	if err := digest.Verify([]byte("tampered")); err == nil {
		t.Fatal("Verify() accepted content that does not match")
	}
}

func TestDigestFromReader(t *testing.T) {
	content := bytes.Repeat([]byte("layer-bytes"), 512)
	digest, size, err := DigestFromReader(bytes.NewReader(content))
	if err != nil {
		t.Fatalf("DigestFromReader() error = %v", err)
	}
	if size != int64(len(content)) {
		t.Fatalf("size = %d, want %d", size, len(content))
	}
	if digest != DigestOf(content) {
		t.Fatalf("DigestFromReader = %s, want %s", digest, DigestOf(content))
	}
}

func TestMustParseDigestPanicsOnInvalid(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("MustParseDigest did not panic on an invalid value")
		}
	}()
	MustParseDigest("not-a-digest")
}
