// Package digest defines Digest, the identity of a blob in the
// content-addressable storage.
//
// labbuild supports only SHA-256, the default digest function of the Remote
// Execution API.
package digest

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"strconv"

	repb "github.com/bazelbuild/remote-apis/build/bazel/remote/execution/v2"
)

// Digest identifies a blob by the SHA-256 hash of its content and its size in
// bytes.
//
// Every Digest created by this package is well-formed: the hash is 64
// lowercase hexadecimal characters and the size is not negative. The zero
// value is not a valid Digest.
type Digest struct {
	hash string
	size int64
}

// Empty is the digest of the empty blob.
var Empty = OfBytes(nil)

// New returns the digest with the given hex-encoded SHA-256 hash and size.
func New(hash string, size int64) (Digest, error) {
	if len(hash) != 2*sha256.Size {
		return Digest{}, fmt.Errorf("invalid digest hash %q: want %d hex characters", hash, 2*sha256.Size)
	}
	for _, c := range hash {
		if !('0' <= c && c <= '9' || 'a' <= c && c <= 'f') {
			return Digest{}, fmt.Errorf("invalid digest hash %q: want lowercase hex", hash)
		}
	}
	if size < 0 {
		return Digest{}, fmt.Errorf("invalid digest size %d: must not be negative", size)
	}
	return Digest{hash: hash, size: size}, nil
}

// FromProto converts a digest received through the Remote Execution API.
func FromProto(d *repb.Digest) (Digest, error) {
	if d == nil {
		return Digest{}, errors.New("missing digest")
	}
	return New(d.GetHash(), d.GetSizeBytes())
}

// OfBytes returns the digest of b.
func OfBytes(b []byte) Digest {
	sum := sha256.Sum256(b)
	return Digest{hash: hex.EncodeToString(sum[:]), size: int64(len(b))}
}

// Hash returns the hex-encoded SHA-256 hash.
func (d Digest) Hash() string { return d.hash }

// Size returns the size of the blob in bytes.
func (d Digest) Size() int64 { return d.size }

// Proto returns d as a Remote Execution API digest.
func (d Digest) Proto() *repb.Digest {
	return &repb.Digest{Hash: d.hash, SizeBytes: d.size}
}

// String returns d as "hash/size", the form used in ByteStream resource names.
func (d Digest) String() string {
	return d.hash + "/" + strconv.FormatInt(d.size, 10)
}

// Hasher computes the digest of the data written to it.
type Hasher struct {
	h    hash.Hash
	size int64
}

// NewHasher returns a Hasher that has not seen any data.
func NewHasher() *Hasher {
	return &Hasher{h: sha256.New()}
}

// Write adds p to the data being hashed. It never returns an error.
func (h *Hasher) Write(p []byte) (int, error) {
	h.size += int64(len(p))
	return h.h.Write(p)
}

// Digest returns the digest of the data written so far.
func (h *Hasher) Digest() Digest {
	return Digest{hash: hex.EncodeToString(h.h.Sum(nil)), size: h.size}
}
