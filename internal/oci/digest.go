// Package oci contains the small subset of the OCI / Docker distribution
// specifications that Wayfinder needs in order to take part in a real
// containerd image pull.
//
// It is deliberately stdlib-only and deliberately small. The goal of this
// package is to represent a single-platform image: one manifest, one config
// blob, and its layers, all addressed by sha256 digest. Multi-platform image
// indexes are declared as types for forward compatibility but are not parsed
// or served.
package oci

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"strings"
)

// DigestAlgorithmSHA256 is the only content digest algorithm Wayfinder accepts.
// OCI permits others, but a pull-through mirror that cannot verify sha256
// cannot be trusted to hand bytes to a container runtime.
const DigestAlgorithmSHA256 = "sha256"

// digestHexLength is the number of hex characters in a sha256 digest.
const digestHexLength = 2 * sha256.Size

// Digest is a content-addressable identifier of the form "sha256:<64 hex>".
type Digest string

// ParseDigest validates the textual form of a digest.
func ParseDigest(value string) (Digest, error) {
	algorithm, encoded, found := strings.Cut(value, ":")
	if !found {
		return "", fmt.Errorf("digest %q is missing an algorithm separator", value)
	}
	if algorithm != DigestAlgorithmSHA256 {
		return "", fmt.Errorf("digest %q uses unsupported algorithm %q, only %s is supported",
			value, algorithm, DigestAlgorithmSHA256)
	}
	if len(encoded) != digestHexLength {
		return "", fmt.Errorf("digest %q must have %d hex characters, got %d",
			value, digestHexLength, len(encoded))
	}
	if strings.ToLower(encoded) != encoded {
		return "", fmt.Errorf("digest %q must use lowercase hex", value)
	}
	for _, r := range encoded {
		if !isHexDigit(r) {
			return "", fmt.Errorf("digest %q contains a non-hex character %q", value, string(r))
		}
	}
	return Digest(value), nil
}

// MustParseDigest is ParseDigest for compile-time constants in tests and
// fixtures. It panics on an invalid value.
func MustParseDigest(value string) Digest {
	digest, err := ParseDigest(value)
	if err != nil {
		panic(err)
	}
	return digest
}

// IsZero reports whether the digest is empty.
func (d Digest) IsZero() bool { return d == "" }

// Algorithm returns the digest algorithm, for example "sha256".
func (d Digest) Algorithm() string {
	algorithm, _, _ := strings.Cut(string(d), ":")
	return algorithm
}

// Encoded returns the hex portion of the digest.
func (d Digest) Encoded() string {
	_, encoded, _ := strings.Cut(string(d), ":")
	return encoded
}

// String returns the canonical textual digest.
func (d Digest) String() string { return string(d) }

// Verify reports whether content hashes to this digest.
func (d Digest) Verify(content []byte) error {
	actual := DigestOf(content)
	if actual != d {
		return fmt.Errorf("digest mismatch: expected %s, computed %s", d, actual)
	}
	return nil
}

// DigestOf returns the sha256 digest of content.
func DigestOf(content []byte) Digest {
	sum := sha256.Sum256(content)
	return Digest(DigestAlgorithmSHA256 + ":" + hex.EncodeToString(sum[:]))
}

// DigestFromReader streams content and returns its digest and byte count. It
// does not retain the content, so a caller that needs the bytes must buffer
// them or copy them to a temporary file.
func DigestFromReader(reader io.Reader) (Digest, int64, error) {
	hash := sha256.New()
	written, err := io.Copy(hash, reader)
	if err != nil {
		return "", 0, fmt.Errorf("hashing content: %w", err)
	}
	return Digest(DigestAlgorithmSHA256 + ":" + hex.EncodeToString(hash.Sum(nil))), written, nil
}

func isHexDigit(r rune) bool {
	return (r >= '0' && r <= '9') || (r >= 'a' && r <= 'f')
}
